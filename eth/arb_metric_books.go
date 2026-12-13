package eth

import (
	"encoding/binary"
	"errors"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/arb"
	"github.com/holiman/uint256"
)

const (
	metricParentReadWorkers = 8
	maxMetricParentPools    = 256
)

var (
	metricDataProvider  = common.HexToAddress("0x9bb15fe2b214e37d19a6c59ee7b132e787fdfb2a")
	metricImmutablesSel = crypto.Keccak256([]byte("getImmutables()"))[:4]
	metricDepthLiveSel  = crypto.Keccak256([]byte("getLiquidityDepthLive(address,uint8)"))[:4]
	metricSlot0Sel      = crypto.Keccak256([]byte("slot0(address)"))[:4]
)

type GetMetricBooksArgs struct {
	RequestID    string       `json:"request_id"`
	PostHandle   string       `json:"post_handle"`
	BlockEnv     arb.BlockEnv `json:"block_env"`
	Sender       string       `json:"sender"`
	GasPrice     string       `json:"gas_price"`
	Pools        []string     `json:"pools"`
	BudgetMicros uint64       `json:"budget_us"`
}

type MetricBookResult struct {
	Immutable string `json:"immutable"`
	Data      string `json:"data"`
	Slot0     string `json:"slot0"`
	Error     string `json:"error,omitempty"`
}

type GetMetricBooksResult struct {
	Boot       string             `json:"boot"`
	ParentHash string             `json:"parent_hash"`
	EnvHash    string             `json:"env_hash"`
	Books      []MetricBookResult `json:"books"`
}

type GetMetricBooksAtParentArgs struct {
	ParentHash   string   `json:"parent_hash"`
	Pools        []string `json:"pools"`
	Bins         uint8    `json:"bins,omitempty"`
	FallbackFull bool     `json:"fallback_full,omitempty"`
	BudgetMicros uint64   `json:"budget_us"`
}

type MetricBookAtParentItem struct {
	Pool      string `json:"pool"`
	Immutable string `json:"immutable,omitempty"`
	Data      string `json:"data,omitempty"`
	Slot0     string `json:"slot0,omitempty"`
	FullDepth bool   `json:"full_depth,omitempty"`
	Paused    bool   `json:"paused,omitempty"`
	Error     string `json:"error,omitempty"`
}

type GetMetricBooksAtParentResult struct {
	Boot       string                   `json:"boot"`
	ParentHash string                   `json:"parent_hash"`
	Block      uint64                   `json:"block"`
	Books      []MetricBookAtParentItem `json:"books"`
}

func validateMetricBooks(args *GetMetricBooksArgs) (*big.Int, error) {
	if !isID32Wire(args.RequestID) || !isID32Wire(args.PostHandle) || !isAddressWire(args.Sender) || args.BudgetMicros == 0 {
		return nil, errors.New("arb: invalid Metric book request")
	}
	price, ok := new(big.Int).SetString(args.GasPrice, 10)
	if !ok || price.Sign() < 0 || price.BitLen() > 256 {
		return nil, errors.New("arb: invalid Metric gas price")
	}
	for _, pool := range args.Pools {
		if !isAddressWire(pool) {
			return nil, errors.New("arb: invalid Metric pool")
		}
	}
	return price, nil
}

func isolatedPoolCall(c *poolCaller, target common.Address, data []byte) ([]byte, error) {
	// Metric's view helpers use transient storage to expose their oracle context.
	// Call on the reader's private copy, reverting even successful helper writes.
	snapshot := c.wrapped.Snapshot()
	defer c.wrapped.RevertToSnapshot(snapshot)
	result, _, err := c.evm.Call(c.caller, target, data, vm.NewGasBudget(c.gasCap), uint256.NewInt(0))
	if c.wrapped.Budget().Failed() {
		return nil, ErrReadBudgetTripped
	}
	if err != nil {
		return nil, ErrViewCallReverted
	}
	return result, nil
}

func encodeMetricDepthCall(pool common.Address, bins uint8) []byte {
	data := make([]byte, 0, 4+64)
	data = append(data, metricDepthLiveSel...)
	data = append(data, common.LeftPadBytes(pool.Bytes(), 32)...)
	data = append(data, common.LeftPadBytes([]byte{bins}, 32)...)
	return data
}

func encodeMetricSlot0Call(pool common.Address) []byte {
	data := make([]byte, 0, 4+32)
	data = append(data, metricSlot0Sel...)
	data = append(data, common.LeftPadBytes(pool.Bytes(), 32)...)
	return data
}

// metricDepthGas bounds a full-depth Metric lens read. Its cost follows the
// book's liquidity, not its bin span: live books of 29 and 39 bins need
// 6.7M-7.8M gas for 255 bins (OPT-058), well over the 2M view cap.
const metricDepthGas = 10_000_000

// metricShallowGasCap bounds the shallow price read and its full-depth
// fallback. It keeps the 2M view cap below 40 bins: a 29-bin book needing
// 4.2M gas for one bin took 14-23 ms and doubled every price cache update
// when it fit (OPT-058).
func metricShallowGasCap(caller *poolCaller, immutable []byte) uint64 {
	// getImmutables encodes the inclusive int16 bin bounds in words 9 and 10.
	if len(immutable) >= 11*32 {
		low := int16(binary.BigEndian.Uint16(immutable[9*32+30 : 10*32]))
		high := int16(binary.BigEndian.Uint16(immutable[10*32+30 : 11*32]))
		if int32(high)-int32(low) >= 40 {
			return metricDepthGas
		}
	}
	return caller.gasCap
}

func metricWordUint64(data []byte, offset uint64) (uint64, bool) {
	if offset+32 > uint64(len(data)) {
		return 0, false
	}
	for _, b := range data[offset : offset+24] {
		if b != 0 {
			return 0, false
		}
	}
	return binary.BigEndian.Uint64(data[offset+24 : offset+32]), true
}

func metricLevelsHasLiquidity(data []byte, start uint64, fieldOffset uint64) bool {
	rel, ok := metricWordUint64(data, start+fieldOffset)
	if !ok {
		return false
	}
	array := start + rel
	count, ok := metricWordUint64(data, array)
	if !ok || array+32 > uint64(len(data)) || count > (uint64(len(data))-array-32)/224 {
		return false
	}
	for i := uint64(0); i < count; i++ {
		outOff := array + 32 + i*224 + 128
		for _, b := range data[outOff : outOff+32] {
			if b != 0 {
				return true
			}
		}
	}
	return false
}

func metricDepthHasBothSides(depth []byte) bool {
	start, ok := metricWordUint64(depth, 0)
	if !ok || start+224 > uint64(len(depth)) {
		return false
	}
	return metricLevelsHasLiquidity(depth, start, 160) && metricLevelsHasLiquidity(depth, start, 192)
}

func metricSlot0Paused(slot []byte) bool {
	if len(slot) < 32 {
		return true
	}
	for _, b := range slot[:32] {
		if b != 0 {
			return true
		}
	}
	return false
}

func readMetricBook(caller *poolCaller, pool common.Address) (MetricBookResult, error) {
	immutable, err := isolatedPoolCall(caller, pool, metricImmutablesSel)
	if err != nil {
		return MetricBookResult{}, err
	}
	data := encodeMetricDepthCall(pool, 255)
	// The official depth lens enters quote-only paths restricted to zero origin.
	// Keep the real transaction context for the pool and slot accessors.
	context := caller.evm.TxContext
	offchain := context
	offchain.Origin = common.Address{}
	caller.evm.SetTxContext(offchain)
	depthCaller := *caller
	depthCaller.gasCap = metricDepthGas
	depth, err := isolatedPoolCall(&depthCaller, metricDataProvider, data)
	caller.evm.SetTxContext(context)
	if err != nil {
		return MetricBookResult{}, err
	}
	slot, err := isolatedPoolCall(caller, metricDataProvider, encodeMetricSlot0Call(pool))
	if err != nil {
		return MetricBookResult{}, err
	}
	return MetricBookResult{Immutable: hexutil.Encode(immutable), Data: hexutil.Encode(depth), Slot0: hexutil.Encode(slot)}, nil
}

func readMetricBookAtParent(caller *poolCaller, pool common.Address, bins uint8, fallbackFull bool) (MetricBookAtParentItem, error) {
	item := MetricBookAtParentItem{Pool: strings.ToLower(pool.Hex())}
	slot, err := isolatedPoolCall(caller, metricDataProvider, encodeMetricSlot0Call(pool))
	if err != nil {
		return item, err
	}
	if metricSlot0Paused(slot) {
		item.Slot0 = hexutil.Encode(slot)
		item.Paused = true
		item.Error = "arb: Metric pool paused"
		return item, nil
	}
	immutable, err := isolatedPoolCall(caller, pool, metricImmutablesSel)
	if err != nil {
		return item, err
	}
	depthCaller := *caller
	depthCaller.gasCap = metricDepthGas
	if bins != 255 {
		depthCaller.gasCap = metricShallowGasCap(caller, immutable)
	}
	depth, err := isolatedPoolCall(&depthCaller, metricDataProvider, encodeMetricDepthCall(pool, bins))
	if errors.Is(err, ErrReadBudgetTripped) {
		return item, err
	}
	fullDepth := bins == 255
	if bins == 1 && fallbackFull && (err != nil || !metricDepthHasBothSides(depth)) {
		fullData, fullErr := isolatedPoolCall(&depthCaller, metricDataProvider, encodeMetricDepthCall(pool, 255))
		if fullErr != nil {
			return item, fullErr
		}
		depth = fullData
		fullDepth = true
		err = nil
	}
	if err != nil {
		return item, err
	}
	item.Immutable = hexutil.Encode(immutable)
	item.Data = hexutil.Encode(depth)
	item.Slot0 = hexutil.Encode(slot)
	item.FullDepth = fullDepth
	return item, nil
}

func (api *ArbAPI) GetMetricBooks(args GetMetricBooksArgs) (*GetMetricBooksResult, error) {
	price, err := validateMetricBooks(&args)
	if err != nil {
		return nil, err
	}
	ident := arb.HandleIdentity{OwnerSession: args.RequestID, NodeBootID: api.svc.boot, Identity: args.RequestID}
	base, parent, release, err := api.svc.borrowBase(args.PostHandle, ident)
	if err != nil {
		return nil, err
	}
	defer release()
	x := newTargetExecutor(api.svc.eth.blockchain, parent, base)
	env, err := x.resolveBlockEnv(args.BlockEnv)
	if err != nil {
		return nil, err
	}
	budget := newReadBudget(defaultMaxReads, microsToDuration(args.BudgetMicros))
	caller := api.svc.eth.newPoolCaller(base, env.header, budget)
	caller.evm.SetTxContext(vm.TxContext{Origin: common.HexToAddress(args.Sender), GasPrice: uint256.MustFromBig(price)})
	books := make([]MetricBookResult, len(args.Pools))
	for i, pool := range args.Pools {
		book, readErr := readMetricBook(caller, common.HexToAddress(pool))
		if readErr != nil {
			book.Error = readErr.Error()
		}
		books[i] = book
		if err := budget.CheckDeadline(); err != nil {
			return nil, err
		}
		if budget.Failed() {
			return nil, budget.Err()
		}
	}
	hash, err := blockEnvDigestV3(args.BlockEnv)
	if err != nil {
		return nil, err
	}
	return &GetMetricBooksResult{Boot: api.svc.boot, ParentHash: strings.ToLower(parent.Hash().Hex()), EnvHash: hexutil.Encode(hash[:]), Books: books}, nil
}

func (api *ArbAPI) GetMetricBooksAtParent(args GetMetricBooksAtParentArgs) (*GetMetricBooksAtParentResult, error) {
	if !isID32Wire(args.ParentHash) || args.BudgetMicros == 0 || len(args.Pools) == 0 || len(args.Pools) > maxMetricParentPools {
		return nil, errors.New("arb: invalid Metric parent book request")
	}
	pools := make([]common.Address, len(args.Pools))
	for i, raw := range args.Pools {
		if !isAddressWire(raw) {
			return nil, errors.New("arb: invalid Metric pool")
		}
		pools[i] = common.HexToAddress(raw)
	}
	bins := args.Bins
	if bins == 0 {
		bins = 255
	}
	parentHash := common.HexToHash(args.ParentHash)
	chain := api.svc.eth.blockchain
	parent := chain.GetHeaderByHash(parentHash)
	if parent == nil || chain.GetCanonicalHash(parent.Number.Uint64()) != parentHash {
		return nil, errors.New("arb: Metric parent unavailable")
	}
	base, err := chain.StateAt(parent)
	if err != nil {
		return nil, err
	}
	budget := newReadBudget(defaultMaxReads*uint64(len(pools)), microsToDuration(args.BudgetMicros))
	workers := metricParentReadWorkers
	if workers > len(pools) {
		workers = len(pools)
	}
	if workers < 1 {
		workers = 1
	}
	callers := make([]*poolCaller, workers)
	budgets := make([]*arb.ReadBudget, workers)
	for w := 0; w < workers; w++ {
		budgets[w] = budget.Fork()
		callers[w] = api.svc.eth.newPoolCaller(base, parent, budgets[w])
		callers[w].evm.SetTxContext(vm.TxContext{Origin: common.Address{}, GasPrice: uint256.NewInt(0)})
	}
	books := make([]MetricBookAtParentItem, len(pools))
	errs := runPostPoolReads(len(pools), workers, func(w, i int) error {
		item, readErr := readMetricBookAtParent(callers[w], pools[i], bins, args.FallbackFull)
		if errors.Is(readErr, ErrReadBudgetTripped) {
			return readErr
		}
		if readErr != nil {
			books[i] = MetricBookAtParentItem{
				Pool:  strings.ToLower(pools[i].Hex()),
				Error: readErr.Error(),
			}
		} else {
			books[i] = item
		}
		if err := budgets[w].CheckDeadline(); err != nil {
			return err
		}
		if budgets[w].Failed() {
			return budgets[w].Err()
		}
		return nil
	})
	for w := 0; w < workers; w++ {
		budget.Absorb(budgets[w])
	}
	for _, werr := range errs {
		if werr != nil {
			return nil, werr
		}
	}
	if err := budget.CheckDeadline(); err != nil {
		return nil, err
	}
	if budget.Failed() {
		return nil, budget.Err()
	}
	return &GetMetricBooksAtParentResult{
		Boot:       api.svc.boot,
		ParentHash: strings.ToLower(parent.Hash().Hex()),
		Block:      parent.Number.Uint64(),
		Books:      books,
	}, nil
}
