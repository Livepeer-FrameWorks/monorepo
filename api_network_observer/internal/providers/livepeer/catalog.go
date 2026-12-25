// Package livepeer implements the public Livepeer contract and discovery adapter.
package livepeer

import (
	"context"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/networkobservation"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"
)

const contractABI = `[
 {"type":"function","name":"getContract","inputs":[{"type":"bytes32","name":"id"}],"outputs":[{"type":"address"}],"stateMutability":"view"},
 {"type":"function","name":"getFirstTranscoderInPool","inputs":[],"outputs":[{"type":"address"}],"stateMutability":"view"},
 {"type":"function","name":"getNextTranscoderInPool","inputs":[{"type":"address","name":"addr"}],"outputs":[{"type":"address"}],"stateMutability":"view"},
 {"type":"function","name":"isActiveTranscoder","inputs":[{"type":"address","name":"addr"}],"outputs":[{"type":"bool"}],"stateMutability":"view"},
 {"type":"function","name":"getServiceURI","inputs":[{"type":"address","name":"addr"}],"outputs":[{"type":"string"}],"stateMutability":"view"},
 {"type":"function","name":"getTranscoder","inputs":[{"type":"address","name":"_transcoder"}],"outputs":[{"type":"uint256","name":"lastRewardRound"},{"type":"uint256","name":"rewardCut"},{"type":"uint256","name":"feeShare"},{"type":"uint256","name":"lastActiveStakeUpdateRound"},{"type":"uint256","name":"activationRound"},{"type":"uint256","name":"deactivationRound"},{"type":"uint256","name":"activeCumulativeRewards"},{"type":"uint256","name":"cumulativeRewards"},{"type":"uint256","name":"cumulativeFees"},{"type":"uint256","name":"lastFeeRound"}],"stateMutability":"view"},
 {"type":"function","name":"transcoderTotalStake","inputs":[{"type":"address","name":"_transcoder"}],"outputs":[{"type":"uint256"}],"stateMutability":"view"},
 {"type":"function","name":"currentRound","inputs":[],"outputs":[{"type":"uint256"}],"stateMutability":"view"}
]`

// percDivisor is the BondingManager's PERC_DIVISOR: rewardCut and feeShare are
// parts of one million.
const percDivisor = 1_000_000

// catalogConcurrency bounds the eth_calls one refresh keeps in flight.
const catalogConcurrency = 8

// Keep requests spaced even when several independent contract reads are ready.
const catalogRPCRequestsPerSecond = 10

type ChainReader interface {
	ChainID(context.Context) (*big.Int, error)
	BlockNumber(context.Context) (uint64, error)
	CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error)
}
type Catalog struct {
	Client          ChainReader
	Controller      common.Address
	Environment     string
	ExpectedNetwork string
	rpcLimiter      *rate.Limiter
}

func DialCatalog(ctx context.Context, rpc, controller, network, environment string) (*Catalog, func(), error) {
	if !common.IsHexAddress(controller) || common.HexToAddress(controller) == (common.Address{}) {
		return nil, nil, fmt.Errorf("LIVEPEER_CONTROLLER must be a nonzero contract address")
	}
	c, err := ethclient.DialContext(ctx, rpc)
	if err != nil {
		return nil, nil, err
	}
	return &Catalog{
		Client:          c,
		Controller:      common.HexToAddress(controller),
		Environment:     environment,
		ExpectedNetwork: network,
		rpcLimiter:      rate.NewLimiter(catalogRPCRequestsPerSecond, 1),
	}, c.Close, nil
}

func (c *Catalog) waitForRPC(ctx context.Context) error {
	if c.rpcLimiter == nil {
		return ctx.Err()
	}
	return c.rpcLimiter.Wait(ctx)
}

func (c *Catalog) List(ctx context.Context) ([]networkobservation.Resource, error) {
	if err := c.waitForRPC(ctx); err != nil {
		return nil, err
	}
	network, err := c.Client.ChainID(ctx)
	if err != nil {
		return nil, err
	}
	if c.ExpectedNetwork != "" && network.String() != c.ExpectedNetwork {
		return nil, fmt.Errorf("livepeer RPC: %w", networkobservation.ErrNetworkMismatch)
	}
	if waitErr := c.waitForRPC(ctx); waitErr != nil {
		return nil, waitErr
	}
	block, err := c.Client.BlockNumber(ctx)
	if err != nil {
		return nil, err
	}
	at := new(big.Int).SetUint64(block)
	parsed, err := abi.JSON(strings.NewReader(contractABI))
	if err != nil {
		return nil, err
	}
	callValues := func(ctx context.Context, to common.Address, method string, args ...any) ([]any, error) {
		data, packErr := parsed.Pack(method, args...)
		if packErr != nil {
			return nil, packErr
		}
		if waitErr := c.waitForRPC(ctx); waitErr != nil {
			return nil, fmt.Errorf("%s: %w", method, waitErr)
		}
		result, callErr := c.Client.CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, at)
		if callErr != nil {
			return nil, fmt.Errorf("%s: %w", method, callErr)
		}
		values, unpackErr := parsed.Unpack(method, result)
		if unpackErr != nil || len(values) != len(parsed.Methods[method].Outputs) {
			return nil, fmt.Errorf("invalid %s response", method)
		}
		return values, nil
	}
	call := func(ctx context.Context, to common.Address, method string, args ...any) (any, error) {
		values, callErr := callValues(ctx, to, method, args...)
		if callErr != nil {
			return nil, callErr
		}
		return values[0], nil
	}
	bondValue, err := call(ctx, c.Controller, "getContract", crypto.Keccak256Hash([]byte("BondingManager")))
	if err != nil {
		return nil, err
	}
	registryValue, err := call(ctx, c.Controller, "getContract", crypto.Keccak256Hash([]byte("ServiceRegistry")))
	if err != nil {
		return nil, err
	}
	bonding, bondOK := bondValue.(common.Address)
	registry, registryOK := registryValue.(common.Address)
	if !bondOK || !registryOK {
		return nil, fmt.Errorf("invalid contract address response")
	}
	if bonding == (common.Address{}) || registry == (common.Address{}) {
		return nil, fmt.Errorf("missing Livepeer contract addresses")
	}
	roundsValue, err := call(ctx, c.Controller, "getContract", crypto.Keccak256Hash([]byte("RoundsManager")))
	if err != nil {
		return nil, err
	}
	rounds, roundsOK := roundsValue.(common.Address)
	if !roundsOK || rounds == (common.Address{}) {
		return nil, fmt.Errorf("missing Livepeer RoundsManager address")
	}
	roundValue, err := call(ctx, rounds, "currentRound")
	if err != nil {
		return nil, err
	}
	currentRound, err := uint64Value(roundValue)
	if err != nil {
		return nil, fmt.Errorf("invalid currentRound response: %w", err)
	}
	economics := func(ctx context.Context, addr common.Address) (*networkobservation.Economics, error) {
		values, readErr := callValues(ctx, bonding, "getTranscoder", addr)
		if readErr != nil {
			return nil, readErr
		}
		stakeValue, readErr := call(ctx, bonding, "transcoderTotalStake", addr)
		if readErr != nil {
			return nil, readErr
		}
		stake, stakeOK := stakeValue.(*big.Int)
		if !stakeOK || stake == nil {
			return nil, fmt.Errorf("invalid transcoderTotalStake response")
		}
		lastReward, readErr := uint64Value(values[0])
		if readErr != nil {
			return nil, fmt.Errorf("invalid getTranscoder lastRewardRound: %w", readErr)
		}
		rewardCut, readErr := ppmValue(values[1])
		if readErr != nil {
			return nil, fmt.Errorf("invalid getTranscoder rewardCut: %w", readErr)
		}
		feeShare, readErr := ppmValue(values[2])
		if readErr != nil {
			return nil, fmt.Errorf("invalid getTranscoder feeShare: %w", readErr)
		}
		return &networkobservation.Economics{TotalStake: stake.String(), RewardCutPPM: rewardCut, FeeSharePPM: feeShare, LastRewardRound: lastReward, CurrentRound: currentRound, Block: block}, nil
	}
	first, err := call(ctx, bonding, "getFirstTranscoderInPool")
	if err != nil {
		return nil, err
	}
	current, firstOK := first.(common.Address)
	if !firstOK {
		return nil, fmt.Errorf("invalid transcoder pool response")
	}
	// The pool is a linked list, so its walk is sequential; each member's
	// metadata reads are independent and run concurrently at the same block.
	seen := map[common.Address]bool{}
	pool := []common.Address{}
	for current != (common.Address{}) {
		if seen[current] || len(seen) >= 10000 {
			return nil, fmt.Errorf("invalid or oversized transcoder pool")
		}
		seen[current] = true
		pool = append(pool, current)
		next, err := call(ctx, bonding, "getNextTranscoderInPool", current)
		if err != nil {
			return nil, err
		}
		var nextOK bool
		current, nextOK = next.(common.Address)
		if !nextOK {
			return nil, fmt.Errorf("invalid next transcoder response")
		}
	}
	now := time.Now().UTC()
	listed := make([]*networkobservation.Resource, len(pool))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(catalogConcurrency)
	for i, addr := range pool {
		group.Go(func() error {
			active, err := call(groupCtx, bonding, "isActiveTranscoder", addr)
			if err != nil {
				return err
			}
			uri, err := call(groupCtx, registry, "getServiceURI", addr)
			if err != nil {
				return err
			}
			raw, uriOK := uri.(string)
			isActive, activeOK := active.(bool)
			if !uriOK || !activeOK {
				return fmt.Errorf("invalid transcoder metadata response")
			}
			if !serviceURI(raw) {
				return nil
			}
			facts, err := economics(groupCtx, addr)
			if err != nil {
				return err
			}
			listed[i] = &networkobservation.Resource{Provider: "livepeer", Network: network.String(), Environment: c.Environment, ID: strings.ToLower(addr.Hex()), URI: raw, Active: isActive, CatalogSeen: now, Economics: facts}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	out := []networkobservation.Resource{}
	for _, r := range listed {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, nil
}

// serviceURI reports whether an advertised URI can name an endpoint; other
// pool members stay out of the catalog.
func serviceURI(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && (u.Scheme == "https" || u.Scheme == "http")
}

func uint64Value(value any) (uint64, error) {
	n, ok := value.(*big.Int)
	if !ok || n == nil || n.Sign() < 0 || !n.IsUint64() {
		return 0, fmt.Errorf("value out of range")
	}
	return n.Uint64(), nil
}

func ppmValue(value any) (uint32, error) {
	n, err := uint64Value(value)
	if err != nil || n > percDivisor {
		return 0, fmt.Errorf("value exceeds %d", percDivisor)
	}
	return uint32(n), nil
}
