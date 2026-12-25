package report

import (
	"strings"
	"testing"
	"time"
)

// The logged-out page names IBC's own line, the only line the reporter counts
// as a login (docs/manual/server.md, "The Gateway is logged out").
func TestGatewayLoggedOutAlertNamesIBCLoginLine(t *testing.T) {
	now := time.Date(2026, 10, 27, 23, 45, 0, 0, time.UTC)
	a := GatewayLoggedOutAlert("srv", now, now, "gateway: logged out")
	if want := "shows `IBC: Login has completed`"; !strings.Contains(a.Body, want) {
		t.Errorf("body does not contain %q: %s", want, a.Body)
	}
}
