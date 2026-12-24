package rpc

import "testing"

// A payout is credited back when its receipt says that the transaction failed, and only then.
func TestFailed(t *testing.T) {
	for status, want := range map[string]bool{"0x0": true, "0x1": false, "": false} {
		if got := (&TxReceipt{Status: status}).Failed(); got != want {
			t.Errorf("a receipt with the status %q: failed = %v, want %v", status, got, want)
		}
	}
}
