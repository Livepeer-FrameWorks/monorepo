package handlers

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
)

// errRPCResultNull marks a call the endpoint answered with no value, as some do
// for state they do not keep.
var errRPCResultNull = errors.New("RPC result is null")

// decodeRPCResult decodes a JSON-RPC result. A reply without a result is an
// error. null is an answer only to a caller that passes a pointer to a pointer,
// as for the receipt of a transaction that is not mined; to every other caller
// it is an error, because it would leave a zero value that reads as an answer.
func decodeRPCResult(raw json.RawMessage, result any) error {
	if len(raw) == 0 {
		return errors.New("RPC reply has no result")
	}
	if string(raw) == "null" {
		if target := reflect.TypeOf(result); target == nil || target.Kind() != reflect.Pointer || target.Elem().Kind() != reflect.Pointer {
			return errRPCResultNull
		}
	}
	return json.Unmarshal(raw, result)
}

// parseRPCInt64 reads a hexadecimal quantity that fits an int64.
func parseRPCInt64(value string) (int64, error) {
	quantity, err := parseRPCQuantity(value)
	if err != nil {
		return 0, err
	}
	if !quantity.IsInt64() {
		return 0, fmt.Errorf("quantity %s is out of range", value)
	}
	return quantity.Int64(), nil
}

// ParseAuthorizationState reads the boolean word that the token contract's
// authorizationState returns. Anything but a complete word of 0 or 1 is an
// error: it does not say whether the authorization was used.
func ParseAuthorizationState(result string) (bool, error) {
	word, err := hex.DecodeString(strings.TrimPrefix(result, "0x"))
	if err != nil || len(word) != 32 || !strings.HasPrefix(result, "0x") {
		return false, fmt.Errorf("invalid authorization state %q", result)
	}
	state := new(big.Int).SetBytes(word)
	if state.Cmp(big.NewInt(1)) > 0 {
		return false, fmt.Errorf("authorization state %q is not a boolean", result)
	}
	return state.Sign() == 1, nil
}

// ParseReceiptStatus reports whether a mined transaction succeeded. A status
// other than 0 or 1 is an error: it proves neither success nor a revert.
func ParseReceiptStatus(value string) (bool, error) {
	status, err := parseRPCInt64(value)
	if err != nil || status > 1 {
		return false, fmt.Errorf("invalid receipt status %q", value)
	}
	return status == 1, nil
}

// SameBlockHash reports whether both are the same complete block hash. Two
// missing hashes are not the same block.
func SameBlockHash(a, b string) bool {
	return len(a) == 66 && strings.HasPrefix(a, "0x") && strings.EqualFold(a, b)
}

// check makes sure the receipt says which block holds the transaction and
// whether it succeeded, and brings the status to "0x0" or "0x1".
func (r *TransactionReceipt) check() error {
	succeeded, err := ParseReceiptStatus(r.Status)
	if err != nil {
		return err
	}
	if number, numberErr := parseRPCInt64(r.BlockNumber); numberErr != nil || number == 0 {
		return fmt.Errorf("receipt has invalid block number %q", r.BlockNumber)
	}
	if !SameBlockHash(r.BlockHash, r.BlockHash) {
		return fmt.Errorf("receipt has invalid block hash %q", r.BlockHash)
	}
	r.Status = "0x0"
	if succeeded {
		r.Status = "0x1"
	}
	return nil
}

// quorumKey is what endpoints must agree on: the outcome, its block and its logs.
func (r *TransactionReceipt) quorumKey() string {
	if r == nil {
		return "not mined"
	}
	facts, err := json.Marshal([]any{r.Status, r.BlockNumber, r.BlockHash, r.Logs})
	if err != nil {
		return ""
	}
	return strings.ToLower(string(facts))
}

// quorumReceipt returns the receipt a quorum of the network's endpoints
// reports, or nil when a quorum reports that the transaction is not mined.
func quorumReceipt(ctx context.Context, source quorumSource, network NetworkConfig, txHash string) (*TransactionReceipt, error) {
	return quorumRead(ctx, source, network, "receipt of "+txHash,
		func(ctx context.Context, endpoint string) (*TransactionReceipt, error) {
			var receipt *TransactionReceipt
			if err := source.rpc.CallEndpoint(ctx, endpoint, "eth_getTransactionReceipt", []any{txHash}, &receipt); err != nil {
				return nil, err
			}
			if receipt == nil {
				return nil, nil //nolint:nilnil // nil is the answer "not mined".
			}
			return receipt, receipt.check()
		},
		(*TransactionReceipt).quorumKey)
}

// quorumAuthorizationState reports whether a quorum of the network's endpoints
// says that the USDC contract has consumed the payer's authorization nonce.
func quorumAuthorizationState(ctx context.Context, source quorumSource, network NetworkConfig, payer, nonce string) (bool, error) {
	payerBytes, err := padAddress(payer)
	if err != nil {
		return false, fmt.Errorf("payer: %w", err)
	}
	nonceBytes, err := padBytes32(nonce)
	if err != nil {
		return false, fmt.Errorf("nonce: %w", err)
	}
	callData := append(keccak256([]byte("authorizationState(address,bytes32)"))[0:4:4], payerBytes...)
	callData = append(callData, nonceBytes...)
	params := []any{map[string]string{"to": network.USDCContract, "data": "0x" + hex.EncodeToString(callData)}, "latest"}
	return quorumRead(ctx, source, network, "authorization state",
		func(ctx context.Context, endpoint string) (bool, error) {
			var result string
			if err := source.rpc.CallEndpoint(ctx, endpoint, "eth_call", params, &result); err != nil {
				return false, err
			}
			return ParseAuthorizationState(result)
		},
		func(used bool) string { return fmt.Sprint(used) })
}
