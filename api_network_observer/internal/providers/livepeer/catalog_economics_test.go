package livepeer

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

// Arbitrum One eth_call results recorded at block 0x1fad3f00 against the
// production Controller. Only the pool successor of the first transcoder is
// replaced by the zero address, so the fixture pool has one member.
const (
	recordedBlock      = 0x1fad3f00
	recordedController = "0xD8E8328501E9645d16Cf49539efC04f734606ee4"
	recordedBonding    = "0x35bcf3c30594191d53231e4ff333e8a770453e40"
	recordedRegistry   = "0xc92d3a360b8f9e083ba64de15d95cf8180897431"
	recordedRounds     = "0xdd6f56dcc28d3f5f27084381fe8df634985cc39f"
	recordedFirst      = "0x525419ff5707190389bfb5c87c375d710f5fcb0e"
)

var recordedCalls = map[string]string{
	recordedController + ":e16c7d982517d59a36a86548e38734e8ab416f42afff4bca78706a66ad65750dae7f9e37": "00000000000000000000000035bcf3c30594191d53231e4ff333e8a770453e40",
	recordedController + ":e16c7d9879c5d2a4a07754f4bacb0ffba18ac516030ee589ebc89db8627680c4d4cdb230": "000000000000000000000000c92d3a360b8f9e083ba64de15d95cf8180897431",
	recordedController + ":e16c7d98e8438ea868df48e3fc21f2f087b993c9b1837dc0f6135064161ce7d7a1701fe8": "000000000000000000000000dd6f56dcc28d3f5f27084381fe8df634985cc39f",
	recordedRounds + ":8a19c8bc":  "0000000000000000000000000000000000000000000000000000000000001150",
	recordedBonding + ":88a6c749": "000000000000000000000000525419ff5707190389bfb5c87c375d710f5fcb0e",
	recordedBonding + ":08802374000000000000000000000000525419ff5707190389bfb5c87c375d710f5fcb0e":  "0000000000000000000000000000000000000000000000000000000000000001",
	recordedRegistry + ":214c2a4b000000000000000000000000525419ff5707190389bfb5c87c375d710f5fcb0e": "0000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000001968747470733a2f2f76696e2d6e6f64652e636f6d3a3839333500000000000000",
	recordedBonding + ":5dce9948000000000000000000000000525419ff5707190389bfb5c87c375d710f5fcb0e":  "00000000000000000000000000000000000000000000000000000000000011500000000000000000000000000000000000000000000000000000000000009c40000000000000000000000000000000000000000000000000000000000007c830000000000000000000000000000000000000000000000000000000000000115100000000000000000000000000000000000000000000000000000000000009a3ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff00000000000000000000000000000000000000000000001a23e639664aff186e000000000000000000000000000000000000000000000022dc3878f343889320000000000000000000000000000000000000000000000000000433068d3e850c000000000000000000000000000000000000000000000000000000000000114f",
	recordedBonding + ":9ef9df94000000000000000000000000525419ff5707190389bfb5c87c375d710f5fcb0e":  "00000000000000000000000000000000000000000003d23e49c34c798a4ce93a",
	recordedBonding + ":235c9603000000000000000000000000525419ff5707190389bfb5c87c375d710f5fcb0e":  "0000000000000000000000000000000000000000000000000000000000000000",
}

type recordedChain struct {
	mu     sync.Mutex
	calls  map[string]string
	blocks map[uint64]int
}

func (r *recordedChain) ChainID(context.Context) (*big.Int, error) { return big.NewInt(42161), nil }
func (r *recordedChain) BlockNumber(context.Context) (uint64, error) {
	return recordedBlock, nil
}
func (r *recordedChain) CallContract(_ context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
	r.mu.Lock()
	r.blocks[block.Uint64()]++
	r.mu.Unlock()
	key := strings.ToLower(msg.To.Hex()) + ":" + hex.EncodeToString(msg.Data)
	for k, v := range r.calls {
		if strings.EqualFold(k, key) {
			return hex.DecodeString(v)
		}
	}
	return nil, errors.New("execution reverted")
}

func recordedCatalog(overrides map[string]string) (*Catalog, *recordedChain) {
	calls := map[string]string{}
	for k, v := range recordedCalls {
		calls[strings.ToLower(k)] = v
	}
	for k, v := range overrides {
		if v == "" {
			delete(calls, strings.ToLower(k))
		} else {
			calls[strings.ToLower(k)] = v
		}
	}
	chain := &recordedChain{calls: calls, blocks: map[uint64]int{}}
	return &Catalog{Client: chain, Controller: common.HexToAddress(recordedController), Environment: "production", ExpectedNetwork: "42161"}, chain
}

func TestCatalogSelectorsMatchGoLivepeerBindings(t *testing.T) {
	parsed, err := abi.JSON(strings.NewReader(contractABI))
	if err != nil {
		t.Fatal(err)
	}
	// Selectors printed by go-livepeer's generated eth/contracts bindings.
	for method, selector := range map[string]string{
		"getFirstTranscoderInPool": "88a6c749",
		"getNextTranscoderInPool":  "235c9603",
		"isActiveTranscoder":       "08802374",
		"getTranscoder":            "5dce9948",
		"transcoderTotalStake":     "9ef9df94",
		"currentRound":             "8a19c8bc",
	} {
		if got := hex.EncodeToString(parsed.Methods[method].ID); got != selector {
			t.Errorf("%s selector = %s, want %s", method, got, selector)
		}
	}
	if outputs := parsed.Methods["getTranscoder"].Outputs; len(outputs) != 10 || outputs[1].Name != "rewardCut" || outputs[2].Name != "feeShare" {
		t.Fatalf("getTranscoder output layout differs from BondingManager: %+v", outputs)
	}
}

func TestCatalogDecodesRecordedOrchestratorEconomics(t *testing.T) {
	catalog, chain := recordedCatalog(nil)
	resources, err := catalog.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(resources) != 1 {
		t.Fatalf("resources = %+v", resources)
	}
	r := resources[0]
	if r.ID != recordedFirst || r.URI != "https://vin-node.com:8935" || !r.Active {
		t.Fatalf("catalog identity = %+v", r)
	}
	e := r.Economics
	if e == nil {
		t.Fatal("economics missing")
	}
	if e.TotalStake != "4619623433555153133562170" || e.RewardCutPPM != 40000 || e.FeeSharePPM != 510000 || e.LastRewardRound != 4432 || e.CurrentRound != 4432 || e.Block != recordedBlock {
		t.Fatalf("decoded economics = %+v", e)
	}
	if len(chain.blocks) != 1 || chain.blocks[recordedBlock] != len(recordedCalls) {
		t.Fatalf("calls were not all pinned to the catalog block: %v", chain.blocks)
	}
}

func TestCatalogRefusesInvalidEconomicsInsteadOfPublishingThem(t *testing.T) {
	transcoder := recordedBonding + ":5dce9948000000000000000000000000525419ff5707190389bfb5c87c375d710f5fcb0e"
	// rewardCut above PERC_DIVISOR (1_000_001) is not a valid percentage.
	overCut := recordedCalls[transcoder][:64] + "00000000000000000000000000000000000000000000000000000000000f4241" + recordedCalls[transcoder][128:]
	for name, overrides := range map[string]map[string]string{
		"getTranscoder reverts":        {transcoder: ""},
		"transcoderTotalStake reverts": {recordedBonding + ":9ef9df94000000000000000000000000525419ff5707190389bfb5c87c375d710f5fcb0e": ""},
		"RoundsManager missing":        {recordedController + ":e16c7d98e8438ea868df48e3fc21f2f087b993c9b1837dc0f6135064161ce7d7a1701fe8": "0000000000000000000000000000000000000000000000000000000000000000"},
		"rewardCut out of range":       {transcoder: overCut},
		"short getTranscoder response": {transcoder: recordedCalls[transcoder][:192]},
	} {
		t.Run(name, func(t *testing.T) {
			catalog, _ := recordedCatalog(overrides)
			if resources, err := catalog.List(context.Background()); err == nil {
				t.Fatalf("refresh succeeded with %+v", resources)
			}
		})
	}
}
