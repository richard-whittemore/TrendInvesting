package report

import (
	"fmt"
	"strings"
	"time"
)

// KindGatewayLoggedOut is IB Gateway sitting logged out of IBKR with its unit
// still active: nothing reaches IBKR and no unit has failed to say so (ADR
// 0019, "Alerting"). Its reminders follow the paging policy until the Gateway logs in again
// (alerts-and-dashboard.md, "Paging invariant").
const KindGatewayLoggedOut Kind = "gateway-logged-out"

// GatewayKey is the incident key of a logged-out Gateway (ADR 0019,
// "Alerting"). The joint uses the host alone; callers scope a separate
// instance as host/instance (server.md, "The Traditional IRA's Gateway").
func GatewayKey(host string) string { return "gateway-logged-out:" + host }

// GatewayLoggedOutAlert reports a logged-out Gateway whose outage was first
// observed at the given time (the logout itself may be newer than that), with what the health check said, and the manual's remedy
// (docs/manual/server.md, "The Gateway is logged out"). It repeats, so the
// owner is reminded while it lasts.
func GatewayLoggedOutAlert(host string, since, now time.Time, said string) Alert {
	return Alert{
		Key: GatewayKey(host), Kind: KindGatewayLoggedOut, Severity: Urgent, AccountID: host, At: now, Repeat: true,
		Title: fmt.Sprintf("%s: IB Gateway is logged out", host),
		Body: fmt.Sprintf("The Gateway is logged out of IBKR, outside its restart windows. The Gateway outage has been observed since about %s (checked at %s); the logout itself may be newer than that; its unit may still show active. Nothing reaches IBKR meanwhile: every account this Gateway serves is blind and cannot trade. The check said: %s "+
			"Remedy (docs/manual/server.md, \"The Gateway is logged out\"): check the paper login on IBKR's website first (a refused login there means the password or a lock, not the Gateway); log out of any other session using the paper username. "+
			"If the check says login retries stopped, the start program has stopped the Gateway after 3 login attempts without an accepted login (refused, never finished, or a start that failed) so IBKR cannot lock the login, and a restart is refused until you `sudo rm -f /var/lib/ti-gateway/login-failures`. "+
			"Then `sudo systemctl restart ti-gateway`, approve the phone prompt if it comes, and confirm `journalctl -u ti-gateway` shows `IBC: Login has completed`. Reminders follow the configured paging policy until the Gateway is logged in; it then resolves.",
			since.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339), strings.TrimSpace(said)),
	}
}
