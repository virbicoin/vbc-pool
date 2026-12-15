package proxy

import (
	"errors"
	"log"
	"math/big"
	"strconv"
	"strings"

	"github.com/virbicoin/vbc-pool/rpc"
	"github.com/virbicoin/vbc-pool/util"

	"github.com/ethereum/go-ethereum/common"
)

const maxBacklog = 3

type heightDiffPair struct {
	diff   *big.Int
	height uint64
	// upstream is the node that gave out the work: only it knows the work, so a solution of the
	// block goes to it, even when the proxy has moved to another upstream since
	upstream *rpc.RPCClient
}

type BlockTemplate struct {
	Header               string
	Seed                 string
	Target               string
	Difficulty           *big.Int
	Height               uint64
	GetPendingBlockCache *rpc.GetBlockReplyPart
	headers              map[string]heightDiffPair
}

type Block struct {
	difficulty  *big.Int
	hashNoNonce common.Hash
	nonce       uint64
	mixDigest   common.Hash
	number      uint64
}

func (b Block) Difficulty() *big.Int     { return b.difficulty }
func (b Block) HashNoNonce() common.Hash { return b.hashNoNonce }
func (b Block) Nonce() uint64            { return b.nonce }
func (b Block) MixDigest() common.Hash   { return b.mixDigest }
func (b Block) NumberU64() uint64        { return b.number }

func (s *ProxyServer) fetchBlockTemplate() {
	s.templateMu.Lock()
	defer s.templateMu.Unlock()

	rpc := s.rpc()
	t := s.currentBlockTemplate()
	reply, err := rpc.GetWork()
	if err != nil {
		log.Printf("Error while refreshing block template on %s: %s", rpc.Name, err)
		return
	}
	if len(reply) < 3 {
		log.Printf("Error while refreshing block template on %s: eth_getWork answered %d items", rpc.Name, len(reply))
		return
	}
	// No need to update, we have fresh job. The pending block is read for new work only: asked
	// on every refresh, it made the node build a block that often, and Ovbc logs a deprecation
	// warning for each such request (three proxies kept a pool host's journal under a day)
	if t != nil && t.Header == reply[0] {
		return
	}
	pendingReply, height, diff, err := s.fetchPendingBlock()
	if err != nil {
		log.Printf("Error while refreshing pending block on %s: %s", rpc.Name, err)
		return
	}
	// The block number in the work belongs to this header; the pending block came from a second
	// request, after which a new block may have arrived
	if number, ok := workHeight(reply); ok {
		height = number
	}

	newTemplate := BlockTemplate{
		Header:               reply[0],
		Seed:                 reply[1],
		Target:               reply[2],
		Height:               height,
		Difficulty:           big.NewInt(diff),
		GetPendingBlockCache: pendingReply,
		headers:              make(map[string]heightDiffPair),
	}
	// Copy job backlog and add current one
	newTemplate.headers[reply[0]] = heightDiffPair{
		diff:     util.TargetHexToDiff(reply[2]),
		height:   height,
		upstream: rpc,
	}
	if t != nil {
		for k, v := range t.headers {
			if v.height > height-maxBacklog {
				newTemplate.headers[k] = v
			}
		}
	}
	s.blockTemplate.Store(&newTemplate)
	log.Printf("New block to mine on %s at height %d / %s", rpc.Name, height, reply[0][0:10])

	// Stratum
	if s.sessions != nil {
		go s.broadcastNewJobs()
	}
}

// workHeight is the block number eth_getWork gives as its fourth item (Gvbc and Ovbc both do).
func workHeight(work []string) (uint64, bool) {
	if len(work) < 4 {
		return 0, false
	}
	number, err := strconv.ParseUint(strings.TrimPrefix(work[3], "0x"), 16, 64)
	return number, err == nil
}

func (s *ProxyServer) fetchPendingBlock() (*rpc.GetBlockReplyPart, uint64, int64, error) {
	rpc := s.rpc()
	reply, err := rpc.GetPendingBlock()
	if err != nil {
		log.Printf("Error while refreshing pending block on %s: %s", rpc.Name, err)
		return nil, 0, 0, err
	}
	if reply == nil {
		return nil, 0, 0, errors.New("pending block is empty")
	}
	// OpenEthereum-based clients (e.g. open-virbicoin) return null for a pending
	// block's number per the JSON-RPC spec, so reply.Number is empty. In that case
	// fall back to the latest block height + 1 (Gvbc returns the number, so it keeps
	// working as before).
	var blockNumber uint64
	if reply.Number == "" {
		latest, err := rpc.GetBlockNumber()
		if err != nil {
			log.Printf("Error while fetching latest block number on %s: %s", rpc.Name, err)
			return nil, 0, 0, err
		}
		blockNumber = latest + 1
	} else {
		blockNumber, err = strconv.ParseUint(strings.Replace(reply.Number, "0x", "", -1), 16, 64)
		if err != nil {
			log.Println("Can't parse pending block number")
			return nil, 0, 0, err
		}
	}
	blockDiff, err := strconv.ParseInt(strings.Replace(reply.Difficulty, "0x", "", -1), 16, 64)
	if err != nil {
		log.Println("Can't parse pending block difficulty")
		return nil, 0, 0, err
	}
	return reply, blockNumber, blockDiff, nil
}
