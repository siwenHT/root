package state

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
)

type prefetchTestReader struct {
	StateReader
	accts map[common.Address]*types.StateAccount
	errAt common.Address
}

func (r *prefetchTestReader) Account(addr common.Address) (*types.StateAccount, error) {
	if addr == r.errAt {
		return nil, errors.New("injected read error")
	}
	return r.accts[addr], nil
}

func TestPrefetchBalanceAndNonce(t *testing.T) {
	db := NewDatabaseForTesting()
	base, err := New(types.EmptyRootHash, db)
	if err != nil {
		t.Fatalf("state.New failed: %v", err)
	}
	const n = 512
	accts := make(map[common.Address]*types.StateAccount, n)
	addrs := make([]common.Address, 0, n+2)
	for i := 1; i <= n; i++ {
		addr := common.BigToAddress(big.NewInt(int64(i)))
		accts[addr] = &types.StateAccount{
			Nonce:    uint64(i * 3),
			Balance:  uint256.NewInt(uint64(i) * 1_000_000),
			Root:     types.EmptyRootHash,
			CodeHash: types.EmptyCodeHash.Bytes(),
		}
		addrs = append(addrs, addr)
	}
	missingAddr := common.BigToAddress(big.NewInt(99999))
	errAddr := common.BigToAddress(big.NewInt(88888))
	addrs = append(addrs, missingAddr, errAddr)

	rawReader := &prefetchTestReader{StateReader: base.Reader(), accts: accts, errAt: errAddr}
	wrapped := newStateReaderWithStats(newStateReaderWithCache(rawReader))
	sdb, err := NewWithReader(types.EmptyRootHash, db, newReader(base.Reader(), wrapped))
	if err != nil {
		t.Fatalf("NewWithReader failed: %v", err)
	}

	got := sdb.PrefetchBalanceAndNonce(addrs, 4)
	if len(got) != len(addrs) {
		t.Fatalf("prefetched len = %d, want %d", len(got), len(addrs))
	}
	if got[n+1].Valid {
		t.Fatalf("expected error addr to have Valid=false")
	}
	if miss := got[n]; !miss.Valid || miss.Nonce != 0 || !miss.Balance.IsZero() {
		t.Fatalf("unexpected missing addr result: %+v", miss)
	}
	for i := 0; i < n; i++ {
		addr := addrs[i]
		item := got[i]
		if !item.Valid {
			t.Fatalf("missing valid flag for addr %s", addr.Hex())
		}
		wantBal, wantNonce := sdb.GetBalanceAndNonce(addr)
		if item.Nonce != wantNonce || item.Balance.Cmp(wantBal) != 0 {
			t.Fatalf("addr %s mismatch: got (%v,%d), want (%v,%d)", addr.Hex(), item.Balance, item.Nonce, wantBal, wantNonce)
		}
	}

	// Dirty stateObjects must disable prefetch so in-memory mutations are never bypassed.
	sdb.SetNonce(addrs[0], 777, 0)
	if dirty := sdb.PrefetchBalanceAndNonce(addrs[:4], 4); dirty != nil {
		t.Fatalf("expected nil prefetch on dirty StateDB, got %d entries", len(dirty))
	}
}
