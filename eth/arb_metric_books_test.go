package eth

import (
	"encoding/binary"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/eth/arb"
)

func TestMetricBooksUsePostStateChildAndIsolatedCalls(t *testing.T) {
	x, _, chain := prefixFixture(t)
	defer chain.Stop()
	node := &Ethereum{blockchain: chain}
	svc, err := node.newArbService(arbServiceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	identity := arb.HandleIdentity{OwnerSession: arb.RandomID32(), NodeBootID: svc.boot, Identity: arb.RandomID32()}
	parent, _, err := svc.pinParent(identity, x.parent.Hash(), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.releaseParent(parent)
	post, header, release, err := svc.borrowBase(parent, identity)
	if err != nil {
		t.Fatal(err)
	}
	pool := common.HexToAddress("0x0000000000000000000000000000000000000033")
	// Increment storage, then return it with the actual child and transaction context.
	code := common.FromHex("0x6000546001016000556000546000524360205242604052326060523a60805260a06000f3")
	for _, address := range []common.Address{pool, metricDataProvider} {
		post.SetCode(address, code, 0)
		post.SetState(address, common.Hash{}, common.BigToHash(big.NewInt(42)))
	}
	child := svc.registerPostChild(parent, identity, post, header)
	release()
	defer svc.releaseParent(child)
	args := GetMetricBooksArgs{RequestID: identity.Identity, PostHandle: child, BlockEnv: validEnvForExecutor(x),
		Sender: "0x0000000000000000000000000000000000000012", GasPrice: "50000000",
		BudgetMicros: 5_000_000, Pools: []string{pool.Hex()}}
	api := &ArbAPI{svc: svc}
	result, err := api.GetMetricBooks(args)
	if err != nil {
		t.Fatal(err)
	}
	for index, value := range []string{result.Books[0].Immutable, result.Books[0].Data, result.Books[0].Slot0} {
		raw, err := hexutil.Decode(value)
		if err != nil || len(raw) != 160 {
			t.Fatalf("bad EVM return: %s (%v)", value, err)
		}
		values := make([]*big.Int, 5)
		for i := range values {
			values[i] = new(big.Int).SetBytes(raw[i*32 : (i+1)*32])
		}
		expectedOrigin := common.HexToAddress(args.Sender)
		if index == 1 {
			expectedOrigin = common.Address{}
		}
		if values[0].Uint64() != 43 || values[1].String() != args.BlockEnv.Number || values[2].String() != args.BlockEnv.TimestampSeconds ||
			common.BigToAddress(values[3]) != expectedOrigin || values[4].String() != args.GasPrice {
			t.Fatalf("wrong post state or child context: %v", values)
		}
	}
	if post.GetState(pool, common.Hash{}) != common.BigToHash(big.NewInt(42)) ||
		post.GetState(metricDataProvider, common.Hash{}) != common.BigToHash(big.NewInt(42)) || len(x.base.GetCode(pool)) != 0 {
		t.Fatal("Metric reads changed the borrowed post state or parent")
	}
	if result.Boot != svc.boot || result.ParentHash != x.parent.Hash().Hex() {
		t.Fatal("lost state identity")
	}
	args.BlockEnv.ParentHash = common.Hash{}.Hex()
	if _, err := api.GetMetricBooks(args); err == nil {
		t.Fatal("accepted a different parent")
	}
	args.BlockEnv = validEnvForExecutor(x)
	args.BudgetMicros = 1
	if _, err := api.GetMetricBooks(args); err == nil {
		t.Fatal("accepted an expired Metric reader budget")
	}
	args.BudgetMicros = 5_000_000
	args.Pools = []string{"bad-pool"}
	if _, err := api.GetMetricBooks(args); err == nil {
		t.Fatal("accepted malformed external pool address")
	}
}

func TestMetricDepthGasKeepsOtherViewGasCaps(t *testing.T) {
	x, _, chain := prefixFixture(t)
	defer chain.Stop()
	caller := newPoolCallerOver(chain, x.base, x.parent, newReadBudget(defaultMaxReads, time.Second))
	deep := common.HexToAddress("0x06c24ec733b33fb9f57f4c2ca1f3a4fab16b686e")
	ordinary := common.HexToAddress("0x213de872f182ef96ae7025e13224237acd4bc562")
	heavy := common.HexToAddress("0x0000000000000000000000000000000000000104")
	// Return 32 bytes. Only the two-argument depth entry expands memory by 1 MiB,
	// which costs more than viewGas and less than metricDepthGas.
	lens := common.FromHex("0x60443614600c5760206000f35b6001621000005260206000f3")
	// Return getImmutables-shaped words with 100 or 26 bins starting at zero.
	caller.wrapped.SetCode(deep, common.FromHex("0x6063610140526101606000f3"), 0)
	caller.wrapped.SetCode(ordinary, common.FromHex("0x6019610140526101606000f3"), 0)
	// getImmutables itself expands memory by 1 MiB: still bounded by viewGas.
	caller.wrapped.SetCode(heavy, common.FromHex("0x600162100000526101606000f3"), 0)
	caller.wrapped.SetCode(metricDataProvider, lens, 0)
	for _, pool := range []common.Address{deep, ordinary} {
		book, err := readMetricBook(caller, pool)
		if err != nil || book.Data == "" || book.Slot0 == "" || book.Immutable == "" {
			t.Fatalf("depth read of %s failed: %+v, %v", pool, book, err)
		}
	}
	if _, err := readMetricBook(caller, heavy); err != ErrViewCallReverted {
		t.Fatalf("getImmutables must keep the view gas cap, got %v", err)
	}
}

func TestMetricLargeDepthAllowsBooksOverFiveMillionGas(t *testing.T) {
	x, _, chain := prefixFixture(t)
	defer chain.Stop()
	caller := newPoolCallerOver(chain, x.base, x.parent, newReadBudget(defaultMaxReads, time.Second))
	deep := common.HexToAddress("0x06c24ec733b33fb9f57f4c2ca1f3a4fab16b686e")
	// The two-argument depth entry expands memory to 0x1c0020 bytes, about
	// 6.6M gas: over the former 5M allowance, under metricDepthGas.
	lens := common.FromHex("0x60443614600c5760206000f35b6001621c00005260206000f3")
	caller.wrapped.SetCode(deep, common.FromHex("0x6063610140526101606000f3"), 0)
	caller.wrapped.SetCode(metricDataProvider, lens, 0)
	book, err := readMetricBook(caller, deep)
	if err != nil || book.Data == "" || book.Slot0 == "" || book.Immutable == "" {
		t.Fatalf("depth read over 5M gas failed: %+v, %v", book, err)
	}
}

func TestMetricNarrowBookDepthAllowsOverViewGas(t *testing.T) {
	x, _, chain := prefixFixture(t)
	defer chain.Stop()
	caller := newPoolCallerOver(chain, x.base, x.parent, newReadBudget(defaultMaxReads, time.Second))
	narrow := common.HexToAddress("0x611f9025c3b319e8e3bf89142704d2eab25dae1a")
	// A 29-bin book (high word 0x1d) whose depth read costs about 6.6M gas, as
	// live 29- and 39-bin books did: the bin span must not pick the 2M view cap.
	lens := common.FromHex("0x60443614600c5760206000f35b6001621c00005260206000f3")
	caller.wrapped.SetCode(narrow, common.FromHex("0x601d610140526101606000f3"), 0)
	caller.wrapped.SetCode(metricDataProvider, lens, 0)
	book, err := readMetricBook(caller, narrow)
	if err != nil || book.Data == "" {
		t.Fatalf("narrow book depth read over view gas failed: %+v, %v", book, err)
	}
	item, err := readMetricBookAtParent(caller, narrow, 255, false)
	if err != nil || item.Error != "" || item.Data == "" {
		t.Fatalf("narrow book parent depth read over view gas failed: %+v, %v", item, err)
	}
	// The shallow price read and its full-depth fallback keep the view cap.
	if item, err := readMetricBookAtParent(caller, narrow, 1, true); err == nil && item.Error == "" {
		t.Fatalf("narrow shallow read must keep the view gas cap: %+v", item)
	}
}

func appendU256Word(buf []byte, val uint64) []byte {
	var word [32]byte
	binary.BigEndian.PutUint64(word[24:], val)
	return append(buf, word[:]...)
}

func encodeMetricDepthPayload(bidOut uint64, askOut uint64) []byte {
	// Outer ABI wrapper: offset 32 (word 0), then struct body starting at word 1 (byte 32):
	// body+0..159: 5 unused header words (bid/ask prices etc.)
	// body+160: rel offset to asks array = 224
	// body+192: rel offset to bids array = 224 + 32 + 224 = 480
	// each array: count=1 (32B), 1 entry (224B, with output at entry+128)
	out := make([]byte, 0, 32+224+2*(32+224))
	out = appendU256Word(out, 32)
	for i := 0; i < 5; i++ {
		out = appendU256Word(out, 1)
	}
	out = appendU256Word(out, 224)
	out = appendU256Word(out, 480)
	for _, qty := range []uint64{askOut, bidOut} {
		out = appendU256Word(out, 1) // array len = 1
		var entry [224]byte
		binary.BigEndian.PutUint64(entry[128+24:128+32], qty)
		out = append(out, entry[:]...)
	}
	return out
}

func TestMetricBooksAtParentParallelIsolatesErrorsAndShortCircuitsPaused(t *testing.T) {
	x, _, chain := prefixFixture(t)
	defer chain.Stop()
	node := &Ethereum{blockchain: chain}
	svc, err := node.newArbService(arbServiceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	api := &ArbAPI{svc: svc}
	healthy := common.HexToAddress("0x0000000000000000000000000000000000000101")
	paused := common.HexToAddress("0x0000000000000000000000000000000000000102")
	broken := common.HexToAddress("0x0000000000000000000000000000000000000103")

	immCode := common.FromHex("0x604260005260406000f3")
	caller := newPoolCallerOver(chain, x.base, x.parent, newReadBudget(defaultMaxReads, time.Second))
	caller.evm.TxContext.Origin = common.Address{}
	caller.wrapped.SetCode(healthy, immCode, 0)
	// Mock provider: on slot0(addr) return non-zero when word[31]==0x02 (paused), else 0;
	// on getLiquidityDepthLive(addr, bins) return 32-byte word=32 when healthy, revert on broken (word[31]==0x03).
	// Selector slot0 = 0xc815641c; for brevity return slot0 from byte compare on calldata byte 35 (paused=2, broken=3):
	// Simple dispatch: check if msg.data.length == 36 (slot0) -> return (calldataload(4)==paused ? 1 : 0) in 32 bytes;
	// else revert if calldataload(4)==broken, else return 32 bytes 0x20.
	var providerCode []byte
	pEmit := func(b ...byte) { providerCode = append(providerCode, b...) }
	// 00: if calldatasize == 36 goto lSlot0 ([5]=lSlot0)
	pEmit(0x36, 0x60, 0x24, 0x14, 0x60, 0x00, 0x57)
	// 07: if calldataload(4) == 0x0103 goto lRev ([15]=lRev)
	pEmit(0x60, 0x04, 0x35, 0x61, 0x01, 0x03, 0x14, 0x60, 0x00, 0x57)
	// return 32-byte word 0x20
	pEmit(0x60, 0x20, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3)
	lRev := byte(len(providerCode))
	pEmit(0x5b, 0x60, 0x00, 0x60, 0x00, 0xfd)
	lSlot0 := byte(len(providerCode))
	pEmit(0x5b, 0x60, 0x04, 0x35, 0x61, 0x01, 0x02, 0x14, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3)
	providerCode[5] = lSlot0
	providerCode[15] = lRev
	caller.wrapped.SetCode(metricDataProvider, providerCode, 0)

	hItem, err := readMetricBookAtParent(caller, healthy, 1, false)
	if err != nil || hItem.Paused || hItem.Error != "" || hItem.Immutable == "" || hItem.Data == "" || hItem.Slot0 == "" {
		t.Fatalf("healthy item failed: %+v err=%v", hItem, err)
	}
	pItem, err := readMetricBookAtParent(caller, paused, 1, false)
	if err != nil || !pItem.Paused || pItem.Immutable != "" || pItem.Data != "" || pItem.Error == "" {
		t.Fatalf("paused pool should short-circuit before immutables/depth: %+v err=%v", pItem, err)
	}
	if _, err := readMetricBookAtParent(caller, broken, 1, false); err == nil {
		t.Fatal("broken pool should return an error")
	}

	// API validation checks
	if _, err := api.GetMetricBooksAtParent(GetMetricBooksAtParentArgs{
		ParentHash: common.Hash{}.Hex(), Pools: []string{healthy.Hex()}, BudgetMicros: 50_000,
	}); err == nil {
		t.Fatal("rejected missing parent failed")
	}
	if _, err := api.GetMetricBooksAtParent(GetMetricBooksAtParentArgs{
		ParentHash: x.parent.Hash().Hex(), Pools: nil, BudgetMicros: 50_000,
	}); err == nil {
		t.Fatal("empty pools must fail")
	}
	if _, err := api.GetMetricBooksAtParent(GetMetricBooksAtParentArgs{
		ParentHash: x.parent.Hash().Hex(), Pools: []string{"bad"}, BudgetMicros: 50_000,
	}); err == nil {
		t.Fatal("malformed pool address must fail")
	}
	// Run live GetMetricBooksAtParent against real canonical parent (pools have no code on genesis, so isolated errors return cleanly per pool)
	res, err := api.GetMetricBooksAtParent(GetMetricBooksAtParentArgs{
		ParentHash:   x.parent.Hash().Hex(),
		Pools:        []string{healthy.Hex(), paused.Hex(), broken.Hex()},
		Bins:         1,
		FallbackFull: true,
		BudgetMicros: 5_000_000,
	})
	if err != nil {
		t.Fatalf("GetMetricBooksAtParent failed: %v", err)
	}
	if res.Boot != svc.boot || res.ParentHash != x.parent.Hash().Hex() || len(res.Books) != 3 {
		t.Fatalf("unexpected GetMetricBooksAtParent envelope: %+v", res)
	}
	for i, addr := range []common.Address{healthy, paused, broken} {
		if res.Books[i].Pool != strings.ToLower(addr.Hex()) || res.Books[i].Error == "" {
			t.Fatalf("expected isolated error for genesis pool %d: %+v", i, res.Books[i])
		}
	}
}

func TestMetricBooksAtParentFallbackFullWhenSingleSided(t *testing.T) {
	both := encodeMetricDepthPayload(10, 20)
	if !metricDepthHasBothSides(both) {
		t.Fatal("expected two-sided liquidity")
	}
	bidOnly := encodeMetricDepthPayload(10, 0)
	if metricDepthHasBothSides(bidOnly) {
		t.Fatal("bid-only must be detected as single-sided")
	}
	askOnly := encodeMetricDepthPayload(0, 20)
	if metricDepthHasBothSides(askOnly) {
		t.Fatal("ask-only must be detected as single-sided")
	}
	if metricDepthHasBothSides([]byte{1, 2, 3}) {
		t.Fatal("truncated buffer must be treated as single-sided")
	}

	x, _, chain := prefixFixture(t)
	defer chain.Stop()
	caller := newPoolCallerOver(chain, x.base, x.parent, newReadBudget(defaultMaxReads, time.Second))
	caller.evm.TxContext.Origin = common.Address{}
	twoSidedPool := common.HexToAddress("0x0000000000000000000000000000000000000201")
	singleSidedPool := common.HexToAddress("0x0000000000000000000000000000000000000202")
	immCode := common.FromHex("0x604260005260406000f3")
	caller.wrapped.SetCode(twoSidedPool, immCode, 0)
	caller.wrapped.SetCode(singleSidedPool, immCode, 0)

	// Store payloads in metricDataProvider code as CODECOPY blocks:
	// Build a contract that inspects len==36 -> 32B zeros; else if calldataload(4)==0x201 -> return both;
	// else if calldataload(36)==1 -> return bidOnly; else return both.
	bothCode := encodeMetricDepthPayload(10, 20)
	singleCode := encodeMetricDepthPayload(10, 0)
	var code []byte
	emit := func(b ...byte) { code = append(code, b...) }
	// 00: CALLDATASIZE, PUSH1 36, EQ, PUSH1 Lslot0, JUMPI  (indices: [5]=Lslot0)
	emit(0x36, 0x60, 0x24, 0x14, 0x60, 0x00, 0x57)
	// 07: PUSH1 4, CALLDATALOAD, PUSH2 0x0201, EQ, PUSH1 Lboth, JUMPI  (indices: [15]=Lboth)
	emit(0x60, 0x04, 0x35, 0x61, 0x02, 0x01, 0x14, 0x60, 0x00, 0x57)
	// 17: PUSH1 36, CALLDATALOAD, PUSH1 1, EQ, PUSH1 Lsingle, JUMPI  (indices: [24]=Lsingle)
	emit(0x60, 0x24, 0x35, 0x60, 0x01, 0x14, 0x60, 0x00, 0x57)
	// 26: PUSH1 Lboth, JUMP (index [27]=Lboth)
	emit(0x60, 0x00, 0x56)
	lSlot0 := byte(len(code))
	emit(0x5b, 0x60, 0x20, 0x60, 0x00, 0xf3)
	lBoth := byte(len(code))
	bothLenHi, bothLenLo := byte(len(bothCode)>>8), byte(len(bothCode))
	emit(0x5b, 0x61, bothLenHi, bothLenLo, 0x61, 0x00, 0x00, 0x60, 0x00, 0x39, 0x61, bothLenHi, bothLenLo, 0x60, 0x00, 0xf3)
	bothOffPos := len(code) - 11
	lSingle := byte(len(code))
	singleLenHi, singleLenLo := byte(len(singleCode)>>8), byte(len(singleCode))
	emit(0x5b, 0x61, singleLenHi, singleLenLo, 0x61, 0x00, 0x00, 0x60, 0x00, 0x39, 0x61, singleLenHi, singleLenLo, 0x60, 0x00, 0xf3)
	singleOffPos := len(code) - 11
	bothDataOff := uint16(len(code))
	code = append(code, bothCode...)
	singleDataOff := uint16(len(code))
	code = append(code, singleCode...)
	code[5] = lSlot0
	code[15] = lBoth
	code[24] = lSingle
	code[27] = lBoth
	binary.BigEndian.PutUint16(code[bothOffPos:bothOffPos+2], bothDataOff)
	binary.BigEndian.PutUint16(code[singleOffPos:singleOffPos+2], singleDataOff)
	caller.wrapped.SetCode(metricDataProvider, code, 0)

	r1, err := readMetricBookAtParent(caller, twoSidedPool, 1, true)
	if err != nil || r1.FullDepth {
		t.Fatalf("two-sided pool at bins=1 must not upgrade: %+v err=%v", r1, err)
	}
	r2, err := readMetricBookAtParent(caller, singleSidedPool, 1, true)
	if err != nil || !r2.FullDepth {
		t.Fatalf("single-sided pool with fallback_full=true must upgrade to bins=255: %+v err=%v", r2, err)
	}
}
