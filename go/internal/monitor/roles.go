package monitor

import (
	"strings"
	"sync"

	"github.com/d1-m4ss/internet-health/internal/config"
)

var knownSiteNames = map[string]string{"google.com": "Google", "cloudflare.com": "Cloudflare", "fast.com": "Netflix Fast.com",
	"youtube.com": "YouTube", "netflix.com": "Netflix", "github.com": "GitHub", "1.1.1.1": "Cloudflare IP", "1.0.0.1": "Cloudflare IP",
	"8.8.8.8": "Google IP", "8.8.4.4": "Google IP", "9.9.9.9": "Quad9 IP"}

// NotificationRoles is notification_roles: human names for notifications (target -> role and display name).
func NotificationRoles(cfg config.Config, gateway string) map[string]Role {
	roles := map[string]Role{}
	if gateway != "" {
		roles[gateway] = Role{"gateway", "Docker gateway"}
	}
	if cfg.RouterIP != "" {
		roles[cfg.RouterIP] = Role{"router", cfg.RouterName}
	}
	for _, s := range cfg.Sites {
		name, ok := knownSiteNames[s]
		if !ok {
			name = s
		}
		roles[s] = Role{"site", name}
	}
	for _, d := range cfg.DNSServersDetail {
		var name string
		if d.IP == cfg.RouterIP {
			name = cfg.RouterName + " DNS"
		} else {
			base := d.IP
			if d.Name != nil && *d.Name != "" {
				base = *d.Name
			}
			name = "DNS " + strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(base, "_DNS", ""), "_", " "))
		}
		roles["dns:"+d.IP] = Role{"dns", name}
	}
	return roles
}

// New builds the monitor of one data folder: the alert-settings.json is created when missing and outages that were
// still open when the previous process ended are closed (as Extension.__init__ does).
func New(m *Monitor) (*Monitor, error) {
	if _, err := m.Store.W.Exec("UPDATE np_outages SET status='stopped',end_ts=last_ts WHERE status='open'"); err != nil {
		return nil, err
	}
	return m, nil
}

// Locker is the lock RecordProbe holds for a whole cycle; settings updates take it too, so a threshold change and a cycle never interleave.
func (m *Monitor) Locker() sync.Locker { return &m.mu }
