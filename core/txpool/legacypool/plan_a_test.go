package legacypool

import (
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/pendingtrace"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
)

func TestPricedListUpdateBaseFee(t *testing.T) {
	all := newLookup()
	p := newPricedList(all)

	txs := make([]*types.Transaction, 0, 20)
	for i := 0; i < 20; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i + 1)))
		tx := types.NewTx(&types.LegacyTx{
			Nonce:    uint64(i),
			To:       &addr,
			Gas:      21000,
			GasPrice: big.NewInt(int64((i + 1) * 100)),
		})
		all.Add(tx)
		p.Put(tx)
		txs = append(txs, tx)
	}

	// First call initializes baseFee (nil -> 0) and builds floating/urgent split.
	p.UpdateBaseFee(new(big.Int), 0)
	if p.urgent.baseFee == nil || !p.urgent.baseFee.IsZero() {
		t.Fatalf("expected baseFee=0 after initial UpdateBaseFee, got %v", p.urgent.baseFee)
	}
	if len(p.floating.list) == 0 {
		t.Fatalf("expected initial UpdateBaseFee to Reheap and populate floating heap")
	}

	// Remove 2 transactions (<25% stale) with unchanged baseFee=0: must NOT reheap yet,
	// stales must track removals, and Underpriced must lazily purge removed root items.
	all.Remove(txs[0].Hash())
	all.Remove(txs[1].Hash())
	p.UpdateBaseFee(new(big.Int), 2)
	if p.stales.Load() != 2 {
		t.Fatalf("expected stales=2 without reheap on unchanged baseFee, got %d", p.stales.Load())
	}
	// Cheapest live tx is now txs[2] (gasPrice=300); probe with 250 must be underpriced.
	probeLow := types.NewTx(&types.LegacyTx{Nonce: 0, Gas: 21000, GasPrice: big.NewInt(250)})
	if !p.Underpriced(probeLow) {
		t.Fatalf("expected 250 to be underpriced when cheapest live tx is 300")
	}
	probeHigh := types.NewTx(&types.LegacyTx{Nonce: 0, Gas: 21000, GasPrice: big.NewInt(350)})
	if p.Underpriced(probeHigh) {
		t.Fatalf("expected 350 not to be underpriced when cheapest live tx is 300")
	}

	// Removing >25% of remaining entries with unchanged baseFee must trigger Reheap and reset stales.
	for i := 2; i < 10; i++ {
		all.Remove(txs[i].Hash())
	}
	p.UpdateBaseFee(new(big.Int), 8)
	if p.stales.Load() != 0 {
		t.Fatalf("expected stales reset to 0 after >25%% stale threshold reheap, got %d", p.stales.Load())
	}
	if len(p.urgent.list)+len(p.floating.list) != all.Count() {
		t.Fatalf("heap size mismatch after reheap: %d vs all=%d", len(p.urgent.list)+len(p.floating.list), all.Count())
	}

	// Actual baseFee change (0 -> 500) must immediately reheap and update baseFee.
	all.Remove(txs[10].Hash())
	p.UpdateBaseFee(big.NewInt(500), 1)
	if p.urgent.baseFee.Cmp(uint256.NewInt(500)) != 0 {
		t.Fatalf("expected baseFee=500, got %v", p.urgent.baseFee)
	}
	if p.stales.Load() != 0 {
		t.Fatalf("expected stales=0 after baseFee change reheap, got %d", p.stales.Load())
	}
}

func TestRunReorgPrefetchFusedNoncesAndTrace(t *testing.T) {
	pool := benchmarkFieldsPoolForTest(t, 400)
	pool.wg.Add(1)
	go pool.scheduleReorgLoop()
	defer func() { close(pool.reorgShutdownCh); pool.wg.Wait() }()

	before := pendingtrace.Snapshot(0, 1).Latest
	old := pool.currentHead.Load()
	next := fieldsHead(old, types.EmptyRootHash)
	pool.Reset(old, next)

	pool.mu.RLock()
	for addr, list := range pool.pending {
		want := list.LastElement().Nonce() + 1
		if got := pool.pendingNonces.get(addr); got != want {
			pool.mu.RUnlock()
			t.Fatalf("pendingNonce mismatch for %s: got %d want %d", addr.Hex(), got, want)
		}
	}
	pool.mu.RUnlock()

	page := pendingtrace.Snapshot(before, pendingtrace.MaxPage)
	found := false
	for _, ev := range page.Events {
		if ev.Stage == "reorg_reset_done" && ev.Parent == next.Hash() && strings.Contains(ev.Outcome, "prefetch_us=") && strings.Contains(ev.Outcome, "demote_us=") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected reorg_reset_done pendingtrace event for parent %s", next.Hash().Hex())
	}
}

func benchmarkFieldsPoolForTest(t *testing.T, accounts int) *LegacyPool {
	t.Helper()
	var b testing.B
	return benchmarkFieldsPool(&b, accounts)
}
