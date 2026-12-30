// Package chequebook exports the chequebooks deployed by the Swarm chequebook
// factory, with their owners and balances.
package chequebook

import (
	"cmp"
	"context"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethersphere/bee/v2/pkg/log"
)

// Options configures an export. All fields but IncludeEmpty are required.
type Options struct {
	Factory         common.Address
	StartBlock      uint64
	EndBlock        uint64 // also the block at which contracts are read
	BlockRangeLimit uint32 // max blocks per log query
	BatchSize       int    // max calls per multicall
	Concurrency     int    // max multicalls in flight
	IncludeEmpty    bool
	Logger          log.Logger
}

// Chequebook is one exported contract. Balance is the amount its owner can
// withdraw, which leaves out hard deposits.
type Chequebook struct {
	Owner   common.Address
	Address common.Address
	Balance *big.Int
}

// Result holds the state of the factory's chequebooks at the end block.
type Result struct {
	Deployed    int
	Funded      int              // with a balance, even if the owner is unreadable
	Chequebooks []Chequebook     // sorted by owner, then address
	Unreadable  []common.Address // contracts that gave no valid answer, sorted
}

// Collect finds the deployed chequebooks and reads their balances and owners.
// It returns either a complete result or an error; contracts that fail to
// answer while the endpoint works are listed as unreadable.
func Collect(ctx context.Context, b Backend, o Options) (*Result, error) {
	block := new(big.Int).SetUint64(o.EndBlock)

	for _, c := range []struct {
		name    string
		address common.Address
	}{
		{name: "factory", address: o.Factory},
		{name: "Multicall3", address: multicallAddress},
	} {
		code, err := b.CodeAt(ctx, c.address, block)
		if err != nil {
			return nil, fmt.Errorf("failed to read code of the %s contract %s at block %d: %w", c.name, c.address, o.EndBlock, stateHint(err))
		}
		if len(code) == 0 {
			return nil, fmt.Errorf("no %s contract at %s in block %d", c.name, c.address, o.EndBlock)
		}
	}

	addresses, err := scan(ctx, b, o.Factory, o.StartBlock, o.EndBlock, uint64(o.BlockRangeLimit), o.Logger)
	if err != nil {
		return nil, err
	}
	if err := verifyCount(ctx, b, o.Factory, o.StartBlock, o.EndBlock, len(addresses)); err != nil {
		return nil, err
	}
	o.Logger.Info("deployments retrieved, reading balances", "chequebooks", len(addresses))

	r := &reader{backend: b, block: block, batchSize: o.BatchSize, concurrency: o.Concurrency, logger: o.Logger}

	balances, err := r.read(ctx, addresses, "liquidBalance")
	if err != nil {
		return nil, err
	}

	result := &Result{Deployed: len(addresses)}
	var selected []Chequebook
	var selectedAddresses []common.Address
	for i, address := range addresses {
		if !balances[i].ok {
			result.Unreadable = append(result.Unreadable, address)
			continue
		}
		balance := balances[i].value.Big()
		if balance.Sign() > 0 {
			result.Funded++
		} else if !o.IncludeEmpty {
			continue
		}
		selected = append(selected, Chequebook{Address: address, Balance: balance})
		selectedAddresses = append(selectedAddresses, address)
	}
	o.Logger.Info("balances read, reading owners", "chequebooks", len(selected), "funded", result.Funded)

	owners, err := r.read(ctx, selectedAddresses, "issuer")
	if err != nil {
		return nil, err
	}
	for i, c := range selected {
		if !owners[i].ok {
			result.Unreadable = append(result.Unreadable, c.Address)
			continue
		}
		c.Owner = common.BytesToAddress(owners[i].value.Bytes())
		result.Chequebooks = append(result.Chequebooks, c)
	}

	slices.SortFunc(result.Chequebooks, func(a, b Chequebook) int {
		return cmp.Or(a.Owner.Cmp(b.Owner), a.Address.Cmp(b.Address))
	})
	slices.SortFunc(result.Unreadable, common.Address.Cmp)

	return result, nil
}
