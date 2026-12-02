package eth

import (
	"errors"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/arb"
)

var fluxPoolEntry = common.HexToAddress("0xff7fe6b6951afd81bc5ef9d205c28e5117012fd8")
var fluxPoolRouter = common.HexToAddress("0xc59086c8ac9e440f68efb13d1abb2ccbef3df4d1")
var fluxPoolVault = common.HexToAddress("0x0f8e0136f09e8b188d21eddf17f65522f81f7151")
var fluxPoolFeeManager = common.HexToAddress("0x25ba19c2971c901aed02c184a69a9ec311ac41f2")
var fluxPoolRegistry = common.HexToAddress("0x00000000000004533fe15556b1e086bb1a72ceae")
var fluxPoolID = common.HexToHash("0xa3b94efb3bde9749d7e2735e0dd4a4c9a7b502bb3c6c44ae30fd35b2563038ae")

var balanceOfSelector = crypto.Keccak256([]byte("balanceOf(address)"))[:4]

type fluxTokenSnapshot struct {
	vaultBal   []byte
	settlerBal []byte
	allowed    bool
	err        error
}

type fluxPoolEnv struct {
	settler         common.Address
	settlerData     []byte
	settlerCodeHash []byte
	baseReady       bool
	blockWord       []byte
	timeWord        []byte
	vaultBalCall    []byte
	settlerBalCall  []byte
	tokenCache      map[common.Address]fluxTokenSnapshot
}

func checkFluxPoolDeployment(c *poolCaller) error {
	if c.wrapped.GetCodeHash(fluxPoolRouter) != common.HexToHash("0x3ea0e37498544aea8437f5a506a308f49f7a2f8f8c7927bf95c1e8163bf16129") ||
		common.BytesToAddress(c.wrapped.GetState(fluxPoolEntry, common.HexToHash("0x1")).Bytes()) != fluxPoolRouter ||
		common.BytesToAddress(c.wrapped.GetState(fluxPoolEntry, common.HexToHash("0x2")).Bytes()) != fluxPoolVault ||
		common.BytesToAddress(c.wrapped.GetState(fluxPoolRouter, common.HexToHash("0xd")).Bytes()) != fluxPoolFeeManager {
		return errors.New("arb: unsupported FluxPool deployment")
	}
	return nil
}

func initFluxPoolEnv(c *poolCaller, explicitSettler *common.Address) (*fluxPoolEnv, error) {
	var settler common.Address
	var settlerData []byte
	if explicitSettler != nil {
		settler = *explicitSettler
		settlerData = common.LeftPadBytes(settler.Bytes(), 32)
	} else {
		registryData := append(crypto.Keccak256([]byte("ownerOf(uint256)"))[:4], common.LeftPadBytes([]byte{2}, 32)...)
		var err error
		settlerData, err = c.staticCall(fluxPoolRegistry, registryData)
		if err != nil {
			return nil, err
		}
		if len(settlerData) != 32 {
			return nil, errors.New("arb: FluxPool settler identity")
		}
		settler = common.BytesToAddress(settlerData)
	}
	c.caller = fluxPoolRouter

	allowed := crypto.Keccak256Hash(common.LeftPadBytes(settler.Bytes(), 32), common.HexToHash("0x4").Bytes())
	control := c.wrapped.GetState(fluxPoolVault, common.HexToHash("0x2"))
	baseReady := control[10] == 0 && control[11] == 0 &&
		common.BytesToAddress(control.Bytes()) == fluxPoolEntry &&
		c.wrapped.GetState(fluxPoolVault, allowed) != (common.Hash{})
	settlerCodeHash := c.wrapped.GetCodeHash(settler).Bytes()
	if c.wrapped.Budget().Failed() {
		return nil, ErrReadBudgetTripped
	}

	vaultBalCall := make([]byte, 0, 36)
	vaultBalCall = append(vaultBalCall, balanceOfSelector...)
	vaultBalCall = append(vaultBalCall, common.LeftPadBytes(fluxPoolVault.Bytes(), 32)...)
	settlerBalCall := make([]byte, 0, 36)
	settlerBalCall = append(settlerBalCall, balanceOfSelector...)
	settlerBalCall = append(settlerBalCall, common.LeftPadBytes(settler.Bytes(), 32)...)

	return &fluxPoolEnv{
		settler:         settler,
		settlerData:     settlerData,
		settlerCodeHash: settlerCodeHash,
		baseReady:       baseReady,
		blockWord:       common.LeftPadBytes(c.evm.Context.BlockNumber.Bytes(), 32),
		timeWord:        common.LeftPadBytes(new(big.Int).SetUint64(c.evm.Context.Time).Bytes(), 32),
		vaultBalCall:    vaultBalCall,
		settlerBalCall:  settlerBalCall,
		tokenCache:      make(map[common.Address]fluxTokenSnapshot),
	}, nil
}

func (e *fluxPoolEnv) tokenState(c *poolCaller, token common.Address) (fluxTokenSnapshot, error) {
	if cached, ok := e.tokenCache[token]; ok {
		return cached, nil
	}
	vaultBal, err := c.staticCall(token, e.vaultBalCall)
	if err != nil {
		if errors.Is(err, ErrReadBudgetTripped) {
			return fluxTokenSnapshot{}, err
		}
		snap := fluxTokenSnapshot{err: err}
		e.tokenCache[token] = snap
		return snap, nil
	}
	if len(vaultBal) != 32 {
		snap := fluxTokenSnapshot{err: errors.New("arb: FluxPool token balance")}
		e.tokenCache[token] = snap
		return snap, nil
	}
	settlerBal, err := c.staticCall(token, e.settlerBalCall)
	if err != nil {
		if errors.Is(err, ErrReadBudgetTripped) {
			return fluxTokenSnapshot{}, err
		}
		snap := fluxTokenSnapshot{err: err}
		e.tokenCache[token] = snap
		return snap, nil
	}
	if len(settlerBal) != 32 {
		snap := fluxTokenSnapshot{err: errors.New("arb: FluxPool token balance")}
		e.tokenCache[token] = snap
		return snap, nil
	}
	slot := crypto.Keccak256Hash(common.LeftPadBytes(token.Bytes(), 32), common.HexToHash("0x3").Bytes())
	allowed := c.wrapped.GetState(fluxPoolVault, slot) != (common.Hash{})
	if c.wrapped.Budget().Failed() {
		return fluxTokenSnapshot{}, ErrReadBudgetTripped
	}
	snap := fluxTokenSnapshot{vaultBal: vaultBal, settlerBal: settlerBal, allowed: allowed}
	e.tokenCache[token] = snap
	return snap, nil
}

func readFluxPoolWithEnv(c *poolCaller, env *fluxPoolEnv, pool common.Hash) ([]byte, error) {
	// The router's pool record starts with the token addresses in swap direction order.
	slot := new(big.Int).SetBytes(crypto.Keccak256(pool.Bytes(), common.HexToHash("0x7").Bytes()))
	var words [11]common.Hash
	for i := range words {
		words[i] = c.wrapped.GetState(fluxPoolRouter, common.BigToHash(slot))
		slot.Add(slot, common.Big1)
	}
	if c.wrapped.Budget().Failed() {
		return nil, ErrReadBudgetTripped
	}
	tokens := [2]common.Address{common.BytesToAddress(words[0][:]), common.BytesToAddress(words[1][:])}
	if tokens[0] == (common.Address{}) || tokens[1] == (common.Address{}) || tokens[0] == tokens[1] {
		return nil, errors.New("arb: unregistered FluxPool pool id")
	}
	// The production pricing router is the FeeManager's authorized reader.
	c.caller = fluxPoolRouter
	feeData := append(common.FromHex("0x9a8f07fc"), pool.Bytes()...)
	feeData = append(feeData, env.settlerData...)
	fee, err := c.staticCall(fluxPoolFeeManager, feeData)
	if err != nil {
		return nil, err
	}
	if len(fee) != 32 || new(big.Int).SetBytes(fee).Cmp(big.NewInt(1_000_000)) >= 0 {
		return nil, errors.New("arb: FluxPool taker fee")
	}
	t0, err := env.tokenState(c, tokens[0])
	if err != nil {
		return nil, err
	}
	if t0.err != nil {
		return nil, t0.err
	}
	t1, err := env.tokenState(c, tokens[1])
	if err != nil {
		return nil, err
	}
	if t1.err != nil {
		return nil, t1.err
	}
	ready := byte(0)
	if env.baseReady && t0.allowed && t1.allowed {
		ready = 1
	}
	data := make([]byte, 0, 21*32)
	data = append(data, env.blockWord...)
	data = append(data, env.timeWord...)
	data = append(data, env.settlerData...)
	data = append(data, fee...)
	data = append(data, t0.vaultBal...)
	data = append(data, t1.vaultBal...)
	data = append(data, t0.settlerBal...)
	data = append(data, t1.settlerBal...)
	data = append(data, common.LeftPadBytes([]byte{ready}, 32)...)
	data = append(data, env.settlerCodeHash...)
	for _, word := range words {
		data = append(data, word[:]...)
	}
	if c.wrapped.Budget().Failed() {
		return nil, ErrReadBudgetTripped
	}
	return data, nil
}

func readFluxPool(c *poolCaller, pool common.Hash, explicitSettler *common.Address) ([]byte, error) {
	if err := checkFluxPoolDeployment(c); err != nil {
		return nil, err
	}
	if c.wrapped.Budget().Failed() {
		return nil, ErrReadBudgetTripped
	}
	env, err := initFluxPoolEnv(c, explicitSettler)
	if err != nil {
		return nil, err
	}
	return readFluxPoolWithEnv(c, env, pool)
}

func readFluxPools(c *poolCaller, pools []common.Hash, explicitSettler *common.Address) ([]FluxPoolStateItem, error) {
	if err := checkFluxPoolDeployment(c); err != nil {
		return nil, err
	}
	if c.wrapped.Budget().Failed() {
		return nil, ErrReadBudgetTripped
	}
	env, err := initFluxPoolEnv(c, explicitSettler)
	if err != nil {
		return nil, err
	}
	items := make([]FluxPoolStateItem, len(pools))
	for i, pool := range pools {
		item := FluxPoolStateItem{PoolID: strings.ToLower(pool.Hex())}
		data, readErr := readFluxPoolWithEnv(c, env, pool)
		if readErr != nil {
			if errors.Is(readErr, ErrReadBudgetTripped) {
				return nil, readErr
			}
			item.Error = readErr.Error()
		} else {
			item.Data = hexutil.Encode(data)
		}
		items[i] = item
		if err := c.wrapped.Budget().CheckDeadline(); err != nil {
			return nil, err
		}
		if c.wrapped.Budget().Failed() {
			return nil, c.wrapped.Budget().Err()
		}
	}
	return items, nil
}

type GetFluxPoolStateArgs struct {
	PoolID       string       `json:"pool_id"`
	Settler      string       `json:"settler,omitempty"`
	ParentHash   string       `json:"parent_hash"`
	RequestID    string       `json:"request_id"`
	PostHandle   string       `json:"post_handle"`
	BlockEnv     arb.BlockEnv `json:"block_env"`
	BudgetMicros uint64       `json:"budget_us"`
}

type GetFluxPoolStateResult struct {
	Boot       string `json:"boot"`
	ParentHash string `json:"parent_hash"`
	EnvHash    string `json:"env_hash"`
	Data       string `json:"data"`
}

type GetFluxPoolStatesArgs struct {
	PoolIDs      []string     `json:"pool_ids"`
	Settler      string       `json:"settler,omitempty"`
	ParentHash   string       `json:"parent_hash"`
	RequestID    string       `json:"request_id"`
	PostHandle   string       `json:"post_handle"`
	BlockEnv     arb.BlockEnv `json:"block_env"`
	BudgetMicros uint64       `json:"budget_us"`
}

type FluxPoolStateItem struct {
	PoolID string `json:"pool_id"`
	Data   string `json:"data,omitempty"`
	Error  string `json:"error,omitempty"`
}

type GetFluxPoolStatesResult struct {
	Boot       string              `json:"boot"`
	ParentHash string              `json:"parent_hash"`
	EnvHash    string              `json:"env_hash"`
	States     []FluxPoolStateItem `json:"states"`
}

func parseExplicitSettler(raw string) (*common.Address, error) {
	if raw == "" {
		return nil, nil
	}
	if !isAddressWire(raw) {
		return nil, errors.New("arb: invalid FluxPool settler")
	}
	addr := common.HexToAddress(raw)
	return &addr, nil
}

// Both parent and post-handle reads use the exact prepared child environment.
func (api *ArbAPI) GetFluxPoolState(args GetFluxPoolStateArgs) (*GetFluxPoolStateResult, error) {
	pool := fluxPoolID
	if args.PoolID != "" {
		if !isID32Wire(args.PoolID) {
			return nil, errors.New("arb: invalid FluxPool pool id")
		}
		pool = common.HexToHash(args.PoolID)
	}
	explicitSettler, err := parseExplicitSettler(args.Settler)
	if err != nil {
		return nil, err
	}
	return api.readPreparedPoolState(args, func(c *poolCaller) ([]byte, error) {
		return readFluxPool(c, pool, explicitSettler)
	})
}

func (api *ArbAPI) GetFluxPoolStates(args GetFluxPoolStatesArgs) (*GetFluxPoolStatesResult, error) {
	if len(args.PoolIDs) == 0 || len(args.PoolIDs) > 64 {
		return nil, errors.New("arb: invalid FluxPool pool_ids count")
	}
	pools := make([]common.Hash, len(args.PoolIDs))
	for i, raw := range args.PoolIDs {
		if !isID32Wire(raw) {
			return nil, errors.New("arb: invalid FluxPool pool id")
		}
		pools[i] = common.HexToHash(raw)
	}
	explicitSettler, err := parseExplicitSettler(args.Settler)
	if err != nil {
		return nil, err
	}
	baseArgs := GetFluxPoolStateArgs{
		Settler:      args.Settler,
		ParentHash:   args.ParentHash,
		RequestID:    args.RequestID,
		PostHandle:   args.PostHandle,
		BlockEnv:     args.BlockEnv,
		BudgetMicros: args.BudgetMicros,
	}
	var items []FluxPoolStateItem
	parentHash, envHash, err := api.withPreparedPoolCaller(baseArgs, defaultMaxReads*uint64(len(pools)), func(c *poolCaller) error {
		var readErr error
		items, readErr = readFluxPools(c, pools, explicitSettler)
		return readErr
	})
	if err != nil {
		return nil, err
	}
	return &GetFluxPoolStatesResult{
		Boot:       api.svc.boot,
		ParentHash: parentHash,
		EnvHash:    envHash,
		States:     items,
	}, nil
}

func (api *ArbAPI) readPreparedPoolState(args GetFluxPoolStateArgs, read func(*poolCaller) ([]byte, error)) (*GetFluxPoolStateResult, error) {
	var result []byte
	parentHash, envHash, err := api.withPreparedPoolCaller(args, defaultMaxReads, func(c *poolCaller) error {
		var readErr error
		result, readErr = read(c)
		return readErr
	})
	if err != nil {
		return nil, err
	}
	return &GetFluxPoolStateResult{Boot: api.svc.boot, ParentHash: parentHash, EnvHash: envHash, Data: hexutil.Encode(result)}, nil
}

func (api *ArbAPI) withPreparedPoolCaller(args GetFluxPoolStateArgs, maxReads uint64, run func(*poolCaller) error) (string, string, error) {
	if args.BudgetMicros == 0 || !isID32Wire(args.ParentHash) {
		return "", "", errors.New("arb: invalid FluxPool request")
	}
	budget := newReadBudget(maxReads, microsToDuration(args.BudgetMicros))
	var caller *poolCaller
	var parent *types.Header
	var envHash string
	if args.PostHandle != "" {
		if !isID32Wire(args.RequestID) || !isID32Wire(args.PostHandle) {
			return "", "", errors.New("arb: invalid FluxPool handle")
		}
		identity := arb.HandleIdentity{OwnerSession: args.RequestID, NodeBootID: api.svc.boot, Identity: args.RequestID}
		base, p, release, err := api.svc.borrowBase(args.PostHandle, identity)
		if err != nil {
			return "", "", err
		}
		defer release()
		if !strings.EqualFold(p.Hash().Hex(), args.ParentHash) {
			return "", "", errors.New("arb: FluxPool parent mismatch")
		}
		env, err := newTargetExecutor(api.svc.eth.blockchain, p, base).resolveBlockEnv(args.BlockEnv)
		if err != nil {
			return "", "", err
		}
		digest, err := blockEnvDigestV3(args.BlockEnv)
		if err != nil {
			return "", "", err
		}
		envHash = hexutil.Encode(digest[:])
		parent = p
		caller = api.svc.eth.newPoolCaller(base, env.header, budget)
	} else {
		chain := api.svc.eth.blockchain
		parent = chain.GetHeaderByHash(common.HexToHash(args.ParentHash))
		if parent == nil {
			return "", "", errors.New("arb: FluxPool parent unavailable")
		}
		base, err := chain.StateAt(parent)
		if err != nil {
			return "", "", err
		}
		if args.BlockEnv.Number == "" {
			child := types.CopyHeader(parent)
			child.Number = new(big.Int).Add(parent.Number, big.NewInt(1))
			caller = api.svc.eth.newPoolCaller(base, child, budget)
		} else {
			env, err := newTargetExecutor(chain, parent, base).resolveBlockEnv(args.BlockEnv)
			if err != nil {
				return "", "", err
			}
			digest, err := blockEnvDigestV3(args.BlockEnv)
			if err != nil {
				return "", "", err
			}
			envHash = hexutil.Encode(digest[:])
			caller = api.svc.eth.newPoolCaller(base, env.header, budget)
		}
	}
	if err := run(caller); err != nil {
		return "", "", err
	}
	if err := budget.CheckDeadline(); err != nil {
		return "", "", err
	}
	return strings.ToLower(parent.Hash().Hex()), envHash, nil
}
