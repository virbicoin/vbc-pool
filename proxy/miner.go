package proxy

import (
	"encoding/binary"
	"log"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"golang.org/x/crypto/sha3"

	"github.com/virbicoin/vbc-pool/rpc"
)

const (
	epochLength    = 30000
	hashBytes      = 64
	hashWords      = 16
	mixBytes       = 128
	mixHashes      = mixBytes / hashBytes
	loopAccesses   = 64
	cacheRounds    = 3
	datasetParents = 256
)

var maxUint256 = new(big.Int).Exp(big.NewInt(2), big.NewInt(256), big.NewInt(0))

// maxCachedEpochs bounds memory use: a verification cache is about 30 MB, and
// shares only ever reference the current epoch or, right after a boundary, the
// previous one.
const maxCachedEpochs = 2

// ethashCaches holds the verification caches of the most recent epochs.
// Building one takes about a second, so it is done once per epoch rather than
// once per submitted share. Entries are read-only after creation.
var ethashCaches = struct {
	sync.Mutex
	byEpoch map[uint64][]uint32
}{byEpoch: make(map[uint64][]uint32)}

// cacheForBlock returns the verification cache for the epoch of blockNum,
// generating it on first use. The lock is held while generating so that
// concurrent shares wait for a single build instead of each starting their own.
func cacheForBlock(blockNum uint64) []uint32 {
	epoch := blockNum / epochLength

	ethashCaches.Lock()
	defer ethashCaches.Unlock()

	if cache, ok := ethashCaches.byEpoch[epoch]; ok {
		return cache
	}
	cache := makeCache(blockNum)
	for len(ethashCaches.byEpoch) >= maxCachedEpochs {
		oldest := epoch
		for e := range ethashCaches.byEpoch {
			if e < oldest {
				oldest = e
			}
		}
		if oldest == epoch {
			// Only newer epochs are cached; serve this one without storing it.
			return cache
		}
		delete(ethashCaches.byEpoch, oldest)
	}
	ethashCaches.byEpoch[epoch] = cache
	return cache
}

func makeSeedHash(epoch uint64) (sh common.Hash) {
	for ; epoch > 0; epoch-- {
		sh = crypto.Keccak256Hash(sh[:])
	}
	return sh
}

// A block solution goes to the node that gave out its work, and again to that node while it gives
// no answer or an error (a timeout, a dropped connection), up to blockSubmitAttempts times and no
// new attempt after blockSubmitWindow: the miner waits for the answer. The node keeps its work for
// several blocks, so a solution whose first attempt never reached it still makes the block. When
// only the answer was lost, Gvbc takes the same solution again and answers true; Ovbc answers false
// (the block is already in its chain). So once an attempt has gone without an answer, a solution the
// node then turns down or never answers for is looked for in the node's chain: it made the block when
// the node's block at its height has its nonce and mix digest. Otherwise it is credited as a share,
// as it is whenever the node does not take it.
var (
	blockSubmitAttempts = 3
	blockSubmitPause    = 500 * time.Millisecond
	blockSubmitWindow   = 15 * time.Second
)

// submitBlock sends a block solution to node, the upstream that gave out its work (the current
// upstream when that is not known): another node does not know the work and turns it down. height
// is the height of the work, where the block is looked for when an attempt went without an answer.
func (s *ProxyServer) submitBlock(node *rpc.RPCClient, params []string, height uint64) (bool, error) {
	if node == nil {
		node = s.rpc()
	}
	start := time.Now()
	for attempt := 1; ; attempt++ {
		ok, err := node.SubmitBlock(params)
		// the node took it, or turned down the first attempt, which certainly reached it
		if ok || (err == nil && attempt == 1) {
			return ok, err
		}
		if err != nil && attempt < blockSubmitAttempts && time.Since(start) < blockSubmitWindow {
			log.Printf("Block submission to %s failed (%v): sending it again", node.Name, err)
			time.Sleep(blockSubmitPause)
			continue
		}
		// An earlier attempt got no answer: it may have made the block, with only its answer lost
		if blockInChain(node, params, height, start) {
			log.Printf("Block at height %d with nonce %s is in the chain of %s: an attempt whose answer was lost made it", height, params[0], node.Name)
			return true, nil
		}
		return ok, err
	}
}

// blockInChain tells whether node's block at height has the solution's nonce and mix digest. While the
// node gives no block there (no answer, or not there yet), it asks again, as the attempts to submit
// do, and once at least.
func blockInChain(node *rpc.RPCClient, params []string, height uint64, start time.Time) bool {
	for attempt := 1; ; attempt++ {
		block, err := node.GetBlockByHeight(int64(height))
		if err == nil && block != nil {
			return strings.EqualFold(block.Nonce, params[0]) && strings.EqualFold(block.MixHash, params[2])
		}
		if attempt >= blockSubmitAttempts || time.Since(start) >= blockSubmitWindow {
			log.Printf("No block at height %d from %s to look for the solution in (error: %v)", height, node.Name, err)
			return false
		}
		time.Sleep(blockSubmitPause)
	}
}

// The record of a block the node took is written to Redis again while Redis gives an error or no
// answer, blockRecordPause apart and with no new attempt after blockRecordWindow: the block is in
// the chain, and until its record is written nobody is credited for it. Redis writes the record
// whole or not at all and leaves a record that is there alone, so an attempt after one whose answer
// was lost finds the block known and adds nothing. It used to be written once, and a block whose
// write failed was credited to no one.
var (
	blockRecordPause  = time.Second
	blockRecordWindow = 30 * time.Second
)

// recordBlock writes the block the node took of login's solution of the work h, with the round it
// ends. It gives whether the solution was known before (the miner sent it twice).
func (s *ProxyServer) recordBlock(login, id string, params []string, shareDiff int64, h heightDiffPair) (bool, error) {
	start := time.Now()
	for attempt := 1; ; attempt++ {
		exist, err := s.backend.WriteBlock(login, id, params, shareDiff, h.diff.Int64(), h.height, s.hashrateExpiration)
		if err == nil {
			// known at a later attempt: an earlier one wrote it, and only its answer was lost
			return exist && attempt == 1, nil
		}
		if time.Since(start) >= blockRecordWindow {
			return false, err
		}
		log.Printf("Failed to record block %d found by %v (%v): writing it again", h.height, login, err)
		time.Sleep(blockRecordPause)
	}
}

// processShare checks a share against the share difficulty of the miner's port p for the work it
// solves (the port's, or the block's when that is lower), and records it with that difficulty. A
// share that also solves the block goes to the node, and is recorded as a block when the node takes
// it, else as a share. It gives whether the share was already known, and whether it is valid.
func (s *ProxyServer) processShare(login, id, ip string, p *port, t *BlockTemplate, params []string) (bool, bool) {
	nonceHex := params[0]
	hashNoNonce := params[1]
	mixDigest := params[2]
	nonce, _ := strconv.ParseUint(strings.Replace(nonceHex, "0x", "", -1), 16, 64)

	h, ok := t.headers[hashNoNonce]
	if !ok {
		log.Printf("Stale share from %v@%v", login, ip)
		return false, false
	}
	shareDiff := p.shareDifficulty(h.diff)

	share := Block{
		number:      h.height,
		hashNoNonce: common.HexToHash(hashNoNonce),
		difficulty:  big.NewInt(shareDiff),
		nonce:       nonce,
		mixDigest:   common.HexToHash(mixDigest),
	}

	block := Block{
		number:      h.height,
		hashNoNonce: common.HexToHash(hashNoNonce),
		difficulty:  h.diff,
		nonce:       nonce,
		mixDigest:   common.HexToHash(mixDigest),
	}

	if !verifyBlock(share) {
		return false, false
	}

	if verifyBlock(block) {
		ok, err := s.submitBlock(h.upstream, params, h.height)
		switch {
		case err != nil:
			log.Printf("Block submission failure at height %v for %v: %v (credited as a share)", h.height, hashNoNonce, err)
		case !ok:
			log.Printf("Block rejected at height %v for %v (credited as a share)", h.height, hashNoNonce)
		default:
			// The record first: the node has the block, and until this is written nobody is
			// credited for it. The new work comes after it (the refresh timer asks for it too).
			exist, err := s.recordBlock(login, id, params, shareDiff, h)
			s.fetchBlockTemplate()
			if exist {
				return true, false
			}
			if err != nil {
				log.Printf("Block %d found by %v@%v is in the chain and NOT recorded (%v): nobody is credited for it, and its round goes on. Nonce %s, seal hash %s, mix digest %s", h.height, login, ip, err, nonceHex, hashNoNonce, mixDigest)
			} else {
				log.Printf("Inserted block %v to backend", h.height)
			}
			log.Printf("Block found by miner %v@%v at height %d", login, ip, h.height)
			return false, true
		}
	}
	exist, err := s.backend.WriteShare(login, id, params, shareDiff, h.height, s.hashrateExpiration)
	if exist {
		return true, false
	}
	if err != nil {
		log.Println("Failed to insert share data into backend:", err)
	}
	return false, true
}

// verifyBlock performs Pure Go ethash PoW verification (no CGO required)
func verifyBlock(block Block) bool {
	blockNum := block.NumberU64()
	cache := cacheForBlock(blockNum)
	datasetSize := calcDatasetSize(blockNum)

	digest, result := hashimotoLight(datasetSize, cache, block.HashNoNonce().Bytes(), block.Nonce())

	// Check mix digest
	if common.BytesToHash(digest) != block.MixDigest() {
		return false
	}

	// Check difficulty target
	target := new(big.Int).Div(maxUint256, block.Difficulty())
	return new(big.Int).SetBytes(result).Cmp(target) <= 0
}

// --- Pure Go Ethash Implementation ---

func fnv(a, b uint32) uint32 {
	return a*0x01000193 ^ b
}

func fnvHash(mix []uint32, data []uint32) {
	for i := range mix {
		mix[i] = fnv(mix[i], data[i])
	}
}

func keccak512(data []byte) []byte {
	h := sha3.NewLegacyKeccak512()
	h.Write(data)
	return h.Sum(nil)
}

func keccak256(data []byte) []byte {
	h := sha3.NewLegacyKeccak256()
	h.Write(data)
	return h.Sum(nil)
}

// makeCache generates the ethash verification cache for a given block number
func makeCache(blockNum uint64) []uint32 {
	epoch := blockNum / epochLength
	size := calcCacheSize(epoch)
	seed := makeSeedHash(epoch)

	n := size / hashBytes
	cache := make([]byte, size)

	// Sequential generation
	src := keccak512(seed[:])
	copy(cache, src)
	for i := uint64(1); i < n; i++ {
		src = keccak512(cache[(i-1)*hashBytes : i*hashBytes])
		copy(cache[i*hashBytes:], src)
	}

	// RandMemoHash
	temp := make([]byte, hashBytes)
	for round := 0; round < cacheRounds; round++ {
		for i := uint64(0); i < n; i++ {
			srcOff := ((i - 1 + n) % n) * hashBytes
			dstOff := binary.LittleEndian.Uint32(cache[i*hashBytes:]) % uint32(n)
			xorOff := uint64(dstOff) * hashBytes

			for j := uint64(0); j < hashBytes; j++ {
				temp[j] = cache[srcOff+j] ^ cache[xorOff+j]
			}
			copy(cache[i*hashBytes:], keccak512(temp))
		}
	}

	// Convert to uint32 array
	result := make([]uint32, size/4)
	for i := range result {
		result[i] = binary.LittleEndian.Uint32(cache[i*4:])
	}
	return result
}

// calcDatasetItem calculates a single dataset item from the cache
func calcDatasetItem(cache []uint32, index uint32) []uint32 {
	rows := uint32(len(cache) / hashWords)
	mix := make([]uint32, hashWords)

	// Initialize with cache data
	copy(mix, cache[index%rows*hashWords:])
	mix[0] ^= index

	// Convert to bytes, hash, convert back
	buf := make([]byte, hashBytes)
	for i, val := range mix {
		binary.LittleEndian.PutUint32(buf[i*4:], val)
	}
	buf = keccak512(buf)
	for i := range mix {
		mix[i] = binary.LittleEndian.Uint32(buf[i*4:])
	}

	// fnv with cache entries
	for i := uint32(0); i < datasetParents; i++ {
		parent := fnv(index^i, mix[i%hashWords]) % rows
		fnvHash(mix, cache[parent*hashWords:parent*hashWords+hashWords])
	}

	// Final hash
	for i, val := range mix {
		binary.LittleEndian.PutUint32(buf[i*4:], val)
	}
	buf = keccak512(buf)
	for i := range mix {
		mix[i] = binary.LittleEndian.Uint32(buf[i*4:])
	}
	return mix
}

// hashimotoLight computes the ethash hash using only the cache (light verification)
func hashimotoLight(datasetSize uint64, cache []uint32, header []byte, nonce uint64) ([]byte, []byte) {
	rows := uint32(datasetSize / mixBytes)

	// Combine header and nonce
	seed := make([]byte, 40)
	copy(seed, header)
	binary.LittleEndian.PutUint64(seed[32:], nonce)
	seed = keccak512(seed)

	seedHead := binary.LittleEndian.Uint32(seed)

	// Initialize mix
	mix := make([]uint32, mixBytes/4)
	for i := 0; i < mixBytes/4; i++ {
		mix[i] = binary.LittleEndian.Uint32(seed[i%16*4:])
	}

	// Main DAG lookup loop
	for i := uint32(0); i < loopAccesses; i++ {
		p := fnv(i^seedHead, mix[i%uint32(mixBytes/4)]) % rows
		for j := 0; j < mixHashes; j++ {
			item := calcDatasetItem(cache, p*uint32(mixHashes)+uint32(j))
			fnvHash(mix[j*hashWords:(j+1)*hashWords], item)
		}
	}

	// Compress mix
	cmix := make([]uint32, mixBytes/4/4)
	for i := 0; i < len(cmix); i++ {
		cmix[i] = fnv(fnv(fnv(mix[i*4], mix[i*4+1]), mix[i*4+2]), mix[i*4+3])
	}

	// Convert compressed mix to bytes (this is the mix digest)
	digest := make([]byte, 32)
	for i, val := range cmix {
		binary.LittleEndian.PutUint32(digest[i*4:], val)
	}

	// Compute final hash: keccak256(seed + cmix)
	result := make([]byte, 64+32)
	copy(result, seed)
	copy(result[64:], digest)

	return digest, keccak256(result)
}

// --- Size calculation tables (simplified) ---

func calcCacheSize(epoch uint64) uint64 {
	// Cache size grows linearly with epoch
	size := uint64(1 << 24) // 16 MB initial
	size += uint64(1<<17) * epoch
	// Round down to prime
	size -= hashBytes
	for !isPrime(size / hashBytes) {
		size -= 2 * hashBytes
	}
	return size
}

func calcDatasetSize(blockNum uint64) uint64 {
	epoch := blockNum / epochLength
	size := uint64(1 << 30) // 1 GB initial
	size += uint64(1<<23) * epoch
	// Round down to prime
	size -= mixBytes
	for !isPrime(size / mixBytes) {
		size -= 2 * mixBytes
	}
	return size
}

func isPrime(n uint64) bool {
	if n < 2 {
		return false
	}
	if n == 2 || n == 3 {
		return true
	}
	if n%2 == 0 || n%3 == 0 {
		return false
	}
	for i := uint64(5); i*i <= n; i += 6 {
		if n%i == 0 || n%(i+2) == 0 {
			return false
		}
	}
	return true
}
