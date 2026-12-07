package eth

import (
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/eth/arb"
)

func TestJobResultPayloadTargetDirtyAccounts(t *testing.T) {
	ok := &arb.JobOutcome{
		Kind:          "target",
		Complete:      true,
		DirtyAccounts: []string{"0x0000000000000000000000000000000000000001", "0x0000000000000000000000000000000000000002"},
	}
	got := jobResultPayload(ok)
	want := map[string]any{"dirty_accounts": ok.DirtyAccounts}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("complete target payload = %#v, want %#v", got, want)
	}

	empty := &arb.JobOutcome{
		Kind:          "target",
		Complete:      true,
		DirtyAccounts: []string{},
	}
	if gotEmpty := jobResultPayload(empty); !reflect.DeepEqual(gotEmpty, map[string]any{"dirty_accounts": []string{}}) {
		t.Fatalf("empty dirty_accounts payload = %#v", gotEmpty)
	}

	incomplete := &arb.JobOutcome{
		Kind:          "target",
		Complete:      false,
		DirtyAccounts: []string{"0x0000000000000000000000000000000000000001"},
	}
	if gotInc := jobResultPayload(incomplete); gotInc != nil {
		t.Fatalf("incomplete target payload = %#v, want nil", gotInc)
	}

	unmeasured := &arb.JobOutcome{Kind: "target", Complete: true}
	if gotNil := jobResultPayload(unmeasured); gotNil != nil {
		t.Fatalf("unmeasured target payload = %#v, want nil", gotNil)
	}
}
