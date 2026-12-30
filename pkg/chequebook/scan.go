package chequebook

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethersphere/batch-export/pkg/ethclientwrapper"
	"github.com/ethersphere/bee/v2/pkg/log"
)

// progressInterval is the minimum time between two progress messages.
const progressInterval = 15 * time.Second

// deployedTopic identifies the factory event. Its only argument, the address of
// the new chequebook, is not indexed.
var deployedTopic = crypto.Keccak256Hash([]byte("SimpleSwapDeployed(address)"))

// createdNonce is the nonce of a factory that has not deployed a chequebook yet:
// contracts start at 1, and the factory deploys its master copy on creation.
const createdNonce = 2

// Backend is the read-only chain access an export needs.
type Backend interface {
	FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error)
	CallContract(ctx context.Context, msg ethereum.CallMsg, blockNumber *big.Int) ([]byte, error)
	CodeAt(ctx context.Context, account common.Address, blockNumber *big.Int) ([]byte, error)
	NonceAt(ctx context.Context, account common.Address, blockNumber *big.Int) (uint64, error)
}

// scan returns the chequebooks the factory deployed from start to end, both
// included, in deployment order. It queries at most limit blocks at a time and
// uses smaller ranges where the endpoint rejects a query, which it does when a
// range holds too many events.
func scan(ctx context.Context, b Backend, factory common.Address, start, end, limit uint64, logger log.Logger) ([]common.Address, error) {
	var (
		addresses    []common.Address
		seen         = make(map[common.Address]struct{})
		size         = limit
		lastProgress = time.Now()
	)

	for from := start; from <= end; {
		to := end
		// Compared this way round so that from+size cannot overflow.
		if end-from >= size {
			to = from + size - 1
		}

		logger.Debug("querying deployments", "fromBlock", from, "toBlock", to)

		logs, err := b.FilterLogs(ctx, ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(from),
			ToBlock:   new(big.Int).SetUint64(to),
			Addresses: []common.Address{factory},
			Topics:    [][]common.Hash{{deployedTopic}},
		})
		if err != nil {
			if ethclientwrapper.IsRejected(err) && to > from {
				size = (to - from + 1) / 2
				logger.Debug("deployment query rejected, using a smaller range", "blocks", size, "error", err)
				continue
			}
			return nil, fmt.Errorf("failed to retrieve deployments for range %d-%d: %w", from, to, err)
		}

		for _, l := range logs {
			if len(l.Data) != common.HashLength {
				return nil, fmt.Errorf("malformed deployment event in transaction %s: %d data bytes, want %d", l.TxHash, len(l.Data), common.HashLength)
			}
			address := common.BytesToAddress(l.Data)
			if _, ok := seen[address]; ok {
				return nil, fmt.Errorf("chequebook %s is reported as deployed twice", address)
			}
			seen[address] = struct{}{}
			addresses = append(addresses, address)
		}

		if time.Since(lastProgress) >= progressInterval {
			lastProgress = time.Now()
			logger.Info("still retrieving deployments...", "block", to, "endBlock", end, "chequebooks", len(addresses))
		}

		from = to + 1
		size = min(size*2, limit)
	}

	return addresses, nil
}

// verifyCount checks the number of deployments found by scan against the nonce
// of the factory, which grows by one with each deployment. It catches endpoints
// that answer a log query without all of its events and without an error.
func verifyCount(ctx context.Context, b Backend, factory common.Address, start, end uint64, found int) error {
	nonce, err := b.NonceAt(ctx, factory, new(big.Int).SetUint64(end))
	if err != nil {
		return fmt.Errorf("failed to read nonce of the factory at block %d: %w", end, stateHint(err))
	}
	if nonce == uint64(found)+createdNonce {
		return nil
	}

	// The difference may be deployments before the start block. Old state is
	// read only here, as the default start block does not need it.
	before := uint64(createdNonce)
	if start > 0 {
		n, err := b.NonceAt(ctx, factory, new(big.Int).SetUint64(start-1))
		if err != nil {
			return fmt.Errorf("failed to read nonce of the factory at block %d: %w", start-1, stateHint(err))
		}
		before = max(before, n)
	}
	if nonce != uint64(found)+before {
		return fmt.Errorf("the endpoint returned %d deployments for blocks %d-%d, but the factory made %d", found, start, end, int64(nonce)-int64(before))
	}
	return nil
}
