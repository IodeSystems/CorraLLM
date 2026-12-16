package proxy

import (
	"testing"

	"github.com/iodesystems/corrallm/internal/config"
)

// A picker marks "no ZDR" before anyone picks: /v1/models says, per model
// and lane, whether a zero-data-retention request may be served there.
func TestModelsSayWhetherZDRMayServe(t *testing.T) {
	prev := isRemote
	isRemote = func(m config.Model) bool { return m.Type == "remote" }
	t.Cleanup(func() { isRemote = prev })
	local := modelTo(t, "http://127.0.0.1:1/v1", "chat")
	logging := local
	logging.Cmd = "llama-server --log-prompts-dir /tmp/p"
	remote := modelTo(t, "http://127.0.0.1:2/v1", "remote")
	remoteZDR := remote
	remoteZDR.ZDR = true
	h, _ := refusalRig(t, map[string]config.Model{"local": local, "logging": logging, "remote": remote, "remote-zdr": remoteZDR},
		map[string]config.Lane{
			"mixed":  {Members: []config.LaneMember{{Model: "remote"}, {Model: "remote-zdr"}, {Model: "local"}}},
			"no-zdr": {Members: []config.LaneMember{{Model: "remote"}, {Model: "logging"}}},
		})
	var out struct {
		Data []struct {
			ID         string   `json:"id"`
			ZDR        *bool    `json:"zdr"`
			ZDRMembers []string `json:"zdr_members"`
		} `json:"data"`
	}
	if c := getJSON(t, h, "/v1/models", &out); c != 200 {
		t.Fatalf("status %d", c)
	}
	want := map[string]bool{"local": true, "logging": false, "remote": false, "remote-zdr": true, "mixed": true, "no-zdr": false}
	seen := 0
	for _, e := range out.Data {
		w, ok := want[e.ID]
		if !ok {
			continue
		}
		seen++
		if e.ZDR == nil || *e.ZDR != w {
			t.Errorf("%s zdr = %v, want %v (always present)", e.ID, e.ZDR, w)
		}
	}
	if seen != len(want) {
		t.Errorf("saw %d of %d entries: %+v", seen, len(want), out.Data)
	}
	for _, e := range out.Data {
		switch e.ID {
		case "mixed":
			if len(e.ZDRMembers) != 2 || e.ZDRMembers[0] != "remote-zdr" || e.ZDRMembers[1] != "local" {
				t.Errorf("mixed zdr_members = %v, want [remote-zdr local] in fallback order", e.ZDRMembers)
			}
		case "no-zdr", "local":
			if e.ZDRMembers != nil {
				t.Errorf("%s zdr_members = %v, want absent", e.ID, e.ZDRMembers)
			}
		}
	}
}
