package chequebook

import (
	"context"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

var testFactory = common.HexToAddress("0xc2d5a532cf69aa9a1378737d8ccdef884b6e7420")

type fakeRPCError struct {
	code int
	msg  string
}

func (e fakeRPCError) Error() string  { return e.msg }
func (e fakeRPCError) ErrorCode() int { return e.code }

type fakeChequebook struct {
	block   uint64
	address common.Address
	owner   common.Address
	balance int64
}

type blockRange struct{ from, to uint64 }

// fakeBackend is an in-memory chain holding the factory's chequebooks.
type fakeBackend struct {
	chequebooks []fakeChequebook
	maxLogs     int                         // logs allowed per query, 0 for no limit
	filterErr   func(from, to uint64) error // injected FilterLogs failure
	mutateLog   func(*types.Log)

	mu       sync.Mutex
	queries  int
	accepted []blockRange

	noCode     common.Address
	codeErr    error
	hidden     int                      // deployments the log queries silently leave out
	callErr    func(n, batch int) error // injected failure of the n-th call
	callResult func(target common.Address, batch int) (callResult, bool)
	calls      int
	blocks     []uint64 // block of every contract read
	ownerReads []common.Address
}

func (f *fakeBackend) FilterLogs(_ context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.queries++
	from, to := q.FromBlock.Uint64(), q.ToBlock.Uint64()
	if f.filterErr != nil {
		if err := f.filterErr(from, to); err != nil {
			return nil, err
		}
	}

	var logs []types.Log
	for _, c := range f.chequebooks[f.hidden:] {
		if c.block < from || c.block > to {
			continue
		}
		l := types.Log{
			Address:     q.Addresses[0],
			Topics:      []common.Hash{q.Topics[0][0]},
			Data:        common.LeftPadBytes(c.address.Bytes(), 32),
			BlockNumber: c.block,
		}
		if f.mutateLog != nil {
			f.mutateLog(&l)
		}
		logs = append(logs, l)
	}
	if f.maxLogs > 0 && len(logs) > f.maxLogs {
		return nil, fakeRPCError{code: -32602, msg: "too many results"}
	}

	f.accepted = append(f.accepted, blockRange{from: from, to: to})
	return logs, nil
}

// CallContract answers aggregate3 calls to the Multicall3 contract.
func (f *fakeBackend) CallContract(_ context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
	args, err := contractsABI.Methods["aggregate3"].Inputs.Unpack(msg.Data[4:])
	if err != nil {
		return nil, err
	}
	calls := *abi.ConvertType(args[0], new([]call)).(*[]call)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++
	f.blocks = append(f.blocks, block.Uint64())
	if f.callErr != nil {
		if err := f.callErr(f.calls, len(calls)); err != nil {
			return nil, err
		}
	}

	results := make([]callResult, len(calls))
	for i, c := range calls {
		results[i] = f.answer(c, len(calls))
	}
	return contractsABI.Methods["aggregate3"].Outputs.Pack(results)
}

func (f *fakeBackend) answer(c call, batch int) callResult {
	if f.callResult != nil {
		if r, ok := f.callResult(c.Target, batch); ok {
			return r
		}
	}
	for _, cb := range f.chequebooks {
		if cb.address != c.Target {
			continue
		}
		switch hexutil.Encode(c.CallData) {
		case "0x1d143848": // issuer()
			f.ownerReads = append(f.ownerReads, cb.address)
			return callResult{Success: true, ReturnData: common.LeftPadBytes(cb.owner.Bytes(), 32)}
		case "0xb7ec1a33": // liquidBalance()
			return callResult{Success: true, ReturnData: common.BigToHash(big.NewInt(cb.balance)).Bytes()}
		}
	}
	return callResult{}
}

func (f *fakeBackend) CodeAt(_ context.Context, account common.Address, block *big.Int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.blocks = append(f.blocks, block.Uint64())
	if f.codeErr != nil {
		return nil, f.codeErr
	}
	if account == f.noCode {
		return nil, nil
	}
	return []byte{0x60}, nil
}

// NonceAt returns the nonce of a factory created in block 100: contracts start
// at 1, and the factory deploys its master copy when it is created.
func (f *fakeBackend) NonceAt(_ context.Context, _ common.Address, block *big.Int) (uint64, error) {
	if block.Uint64() < 100 {
		return 0, nil
	}
	nonce := uint64(2)
	for _, c := range f.chequebooks {
		if c.block <= block.Uint64() {
			nonce++
		}
	}
	return nonce, nil
}

func testAddress(n int) common.Address {
	return common.BigToAddress(big.NewInt(int64(n)))
}

// onePerBlock deploys a chequebook in every block of the range.
func onePerBlock(from, to uint64) []fakeChequebook {
	var out []fakeChequebook
	for b := from; b <= to; b++ {
		out = append(out, fakeChequebook{block: b, address: testAddress(int(b))})
	}
	return out
}
