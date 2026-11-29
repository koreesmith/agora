package notifications

import "testing"

// AGORA-469
func TestAccountMovedPushNamesWhereItWent(t *testing.T) {
	title, body := pushNotifContent("account_moved", "Ana", "ana@new.example")
	if title != "Account moved" || body != "Ana moved to ana@new.example" {
		t.Errorf("got %q, %q", title, body)
	}
}
