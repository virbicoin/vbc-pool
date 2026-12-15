package payouts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/virbicoin/vbc-pool/rpc"
	"github.com/virbicoin/vbc-pool/storage"
)

// The reward vectors around the Quiche fork (block 4,200,000: 8 -> 7 VBC). The same file is tested
// by go-virbicoin, open-virbicoin and vbc-explorer; its amounts come from the written rule, not
// from a client. The pinned hash keeps this copy the same as theirs.
const quicheVectorsSHA256 = "05025d487101ad54472b6938bf8ee37e89593e6bbb242d692e30344370c8ba39"

type quicheVectors struct {
	ChainID         int64  `json:"chainId"`
	ForkBlock       int64  `json:"forkBlock"`
	RewardBeforeWei string `json:"rewardBeforeWei"`
	RewardAfterWei  string `json:"rewardAfterWei"`
	Cases           []struct {
		Name     string   `json:"name"`
		Block    int64    `json:"block"`
		Uncles   []int64  `json:"uncles"`
		MinerWei string   `json:"minerWei"`
		UncleWei []string `json:"uncleWei"`
	} `json:"cases"`
}

func loadQuicheVectors(t *testing.T) quicheVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/quiche_reward_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != quicheVectorsSHA256 {
		t.Fatalf("testdata/quiche_reward_vectors.json is not the shared file: sha256 %x", sum)
	}
	var vectors quicheVectors
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Cases) == 0 {
		t.Fatal("no cases in the vector file")
	}
	return vectors
}

// The unlocker's fork block and the two rewards are the ones of the shared vectors.
func TestQuicheForkBlockMatchesTheVectors(t *testing.T) {
	vectors := loadQuicheVectors(t)
	if vectors.ForkBlock != firstReductionBlock {
		t.Fatalf("firstReductionBlock is %d, the vectors say %d", firstReductionBlock, vectors.ForkBlock)
	}
	if got := getConstReward(vectors.ForkBlock - 1).String(); got != vectors.RewardBeforeWei {
		t.Errorf("reward of the last block before the fork: got %s, want %s", got, vectors.RewardBeforeWei)
	}
	if got := getConstReward(vectors.ForkBlock).String(); got != vectors.RewardAfterWei {
		t.Errorf("reward of the fork block: got %s, want %s", got, vectors.RewardAfterWei)
	}
}

// The pool's pages count down to the same block and show the same two rewards: the VirBiCoin page
// config that deployments copy to www/config.json.
func TestQuicheForkBlockOnThePoolPages(t *testing.T) {
	vectors := loadQuicheVectors(t)
	raw, err := os.ReadFile("../www/config.json.virbicoin")
	if err != nil {
		t.Fatal(err)
	}
	var pages struct {
		Block struct {
			Reward    int64 `json:"reward"`
			Reduction struct {
				FirstBlock int64 `json:"firstBlock"`
				Schedule   []struct {
					Block  int64 `json:"block"`
					Reward int64 `json:"reward"`
				} `json:"schedule"`
			} `json:"reduction"`
		} `json:"block"`
	}
	if err := json.Unmarshal(raw, &pages); err != nil {
		t.Fatal(err)
	}
	if pages.Block.Reduction.FirstBlock != vectors.ForkBlock {
		t.Errorf("www/config.json.virbicoin: firstBlock is %d, the vectors say %d", pages.Block.Reduction.FirstBlock, vectors.ForkBlock)
	}
	inVBC := func(wei string) string { return strings.TrimSuffix(wei, "000000000000000000") }
	if got := fmt.Sprint(pages.Block.Reward); got != inVBC(vectors.RewardBeforeWei) {
		t.Errorf("www/config.json.virbicoin: block.reward is %s, the vectors say %s", got, inVBC(vectors.RewardBeforeWei))
	}
	at := map[int64]string{}
	for _, step := range pages.Block.Reduction.Schedule {
		at[step.Block] = fmt.Sprint(step.Reward)
	}
	if at[0] != inVBC(vectors.RewardBeforeWei) || at[vectors.ForkBlock] != inVBC(vectors.RewardAfterWei) {
		t.Errorf("www/config.json.virbicoin: schedule has %q at block 0 and %q at block %d, the vectors say %s and %s",
			at[0], at[vectors.ForkBlock], vectors.ForkBlock, inVBC(vectors.RewardBeforeWei), inVBC(vectors.RewardAfterWei))
	}
}

// Every case goes through the code that credits a round: handleBlock for the block the pool
// mined (with the uncles it includes), handleUncle for a pool block that ended up as an uncle.
func TestQuicheRewardVectors(t *testing.T) {
	vectors := loadQuicheVectors(t)
	unlocker := &BlockUnlocker{config: &UnlockerConfig{}}
	for _, c := range vectors.Cases {
		if len(c.Uncles) != len(c.UncleWei) {
			t.Fatalf("%s: %d uncles but %d amounts", c.Name, len(c.Uncles), len(c.UncleWei))
		}
		// no transactions, so no fee and no call to the node
		block := &rpc.GetBlockReply{Number: fmt.Sprintf("0x%x", c.Block), Hash: "0xblock"}
		for range c.Uncles {
			block.Uncles = append(block.Uncles, "0xuncle")
		}
		mined := &storage.BlockData{}
		if err := unlocker.handleBlock(block, mined); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if mined.Height != c.Block || mined.Reward.String() != c.MinerWei {
			t.Errorf("%s: block %d credits %s, want %s", c.Name, mined.Height, mined.Reward, c.MinerWei)
		}
		for i, uncleHeight := range c.Uncles {
			uncle := &rpc.GetBlockReply{Number: fmt.Sprintf("0x%x", uncleHeight), Hash: "0xuncle"}
			found := &storage.BlockData{}
			if err := handleUncle(c.Block, uncle, found); err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			if found.UncleHeight != uncleHeight || found.Height != c.Block || found.Reward.String() != c.UncleWei[i] {
				t.Errorf("%s: uncle %d in block %d credits %s, want %s", c.Name, uncleHeight, c.Block, found.Reward, c.UncleWei[i])
			}
		}
	}
}
