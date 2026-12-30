package chequebook

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethersphere/batch-export/pkg/ethclientwrapper"
	"github.com/ethersphere/bee/v2/pkg/log"
	"github.com/ethersphere/bee/v2/pkg/util/abiutil"
)

// multicallAddress is the address of Multicall3, the same on most chains.
var multicallAddress = common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")

// contractsABI holds the few methods an export calls: aggregate3 of Multicall3
// and two getters of the chequebook.
var contractsABI = abiutil.MustParseABI(`[
	{"name":"aggregate3","type":"function","stateMutability":"payable",
	 "inputs":[{"name":"calls","type":"tuple[]","components":[
		{"name":"target","type":"address"},
		{"name":"allowFailure","type":"bool"},
		{"name":"callData","type":"bytes"}]}],
	 "outputs":[{"name":"returnData","type":"tuple[]","components":[
		{"name":"success","type":"bool"},
		{"name":"returnData","type":"bytes"}]}]},
	{"name":"issuer","type":"function","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"address"}]},
	{"name":"liquidBalance","type":"function","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint256"}]}
]`)

// call and callResult mirror the tuples of aggregate3.
type call struct {
	Target       common.Address
	AllowFailure bool
	CallData     []byte
}

type callResult struct {
	Success    bool
	ReturnData []byte
}

// word is a 32 byte return value. It is not ok if the contract failed to
// return one.
type word struct {
	value common.Hash
	ok    bool
}

// reader calls getters of many chequebooks at one block.
type reader struct {
	backend     Backend
	block       *big.Int
	batchSize   int
	concurrency int
	logger      log.Logger
}

// read calls the method, which must return a single word, on every address.
// The result at an index belongs to the address at the same index. Any request
// that keeps failing fails the whole read.
func (r *reader) read(ctx context.Context, addresses []common.Address, method string) ([]word, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		words        = make([]word, len(addresses))
		wg           sync.WaitGroup
		mu           sync.Mutex
		firstErr     error
		done         int
		lastProgress = time.Now()
		starts       = make(chan int)
	)

	for range r.concurrency {
		wg.Go(func() {
			for start := range starts {
				end := min(start+r.batchSize, len(addresses))
				err := r.readBatch(ctx, addresses[start:end], method, words[start:end])

				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
					cancel()
				} else {
					done += end - start
					if time.Since(lastProgress) >= progressInterval {
						lastProgress = time.Now()
						r.logger.Info("still reading chequebooks...", "method", method, "done", done, "total", len(addresses))
					}
				}
				mu.Unlock()
			}
		})
	}

feed:
	for start := 0; start < len(addresses); start += r.batchSize {
		select {
		case starts <- start:
		case <-ctx.Done():
			break feed
		}
	}
	close(starts)
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}
	// The caller can cancel between two batches, when no request reports it.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return words, nil
}

// readBatch fills words with the results for addresses, halving the batch for
// as long as the endpoint rejects it. A chequebook whose call fails inside the
// batch is read once more on its own.
func (r *reader) readBatch(ctx context.Context, addresses []common.Address, method string, words []word) error {
	results, err := r.aggregate(ctx, addresses, method)
	if err != nil {
		if len(addresses) > 1 && splittable(err) {
			half := len(addresses) / 2
			if err := r.readBatch(ctx, addresses[:half], method, words[:half]); err != nil {
				return err
			}
			return r.readBatch(ctx, addresses[half:], method, words[half:])
		}

		return fmt.Errorf("failed to read %s of chequebooks at block %s: %w", method, r.block, stateHint(err))
	}

	copy(words, results)
	if len(addresses) == 1 {
		return nil
	}
	for i := range words {
		if words[i].ok {
			continue
		}
		if err := r.readBatch(ctx, addresses[i:i+1], method, words[i:i+1]); err != nil {
			return err
		}
	}
	return nil
}

func (r *reader) aggregate(ctx context.Context, addresses []common.Address, method string) ([]word, error) {
	calls := make([]call, len(addresses))
	for i, a := range addresses {
		calls[i] = call{Target: a, AllowFailure: true, CallData: contractsABI.Methods[method].ID}
	}

	data, err := contractsABI.Pack("aggregate3", calls)
	if err != nil {
		return nil, fmt.Errorf("pack multicall: %w", err)
	}

	output, err := r.backend.CallContract(ctx, ethereum.CallMsg{To: &multicallAddress, Data: data}, r.block)
	if err != nil {
		return nil, err
	}

	unpacked, err := contractsABI.Unpack("aggregate3", output)
	if err != nil {
		return nil, fmt.Errorf("unpack multicall: %w", err)
	}
	results := *abi.ConvertType(unpacked[0], new([]callResult)).(*[]callResult)
	if len(results) != len(addresses) {
		return nil, fmt.Errorf("multicall returned %d results for %d calls", len(results), len(addresses))
	}

	words := make([]word, len(results))
	for i, res := range results {
		if res.Success && len(res.ReturnData) == common.HashLength {
			words[i] = word{value: common.BytesToHash(res.ReturnData), ok: true}
		}
	}
	return words, nil
}

// stateHint adds the most likely reason to the error of a rejected read:
// endpoints without historical state drop old blocks within minutes.
func stateHint(err error) error {
	if splittable(err) {
		return fmt.Errorf("%w (the endpoint must serve historical state)", err)
	}
	return err
}

// splittable reports whether the endpoint refused the read itself, so that a
// smaller batch may succeed. For contract reads
// the limit exceeded code only means rate limiting, which more requests would
// make worse.
func splittable(err error) bool {
	var rpcErr rpc.Error
	if errors.As(err, &rpcErr) && rpcErr.ErrorCode() == ethclientwrapper.ErrCodeLimitExceeded {
		return false
	}
	return ethclientwrapper.IsRejected(err)
}
