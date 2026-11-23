package configdb

import (
	"context"
	"testing"

	"github.com/iodesystems/corrallm/internal/config"
	"gopkg.in/yaml.v3"
)

// A key's zdr flag (P86) survives the database; a key without it gains none.
func TestKeyZDRSurvivesTheDatabase(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	in := &config.Config{
		PriorityGroups: map[string]config.PriorityGroup{"default": {Weight: 1}},
		Keys: map[string]config.KeyPolicy{
			"private": {Group: "default", ZDR: true},
			"plain":   {Group: "default"},
		},
	}
	if err := Write(ctx, db, in); err != nil {
		t.Fatal(err)
	}
	out, err := Read(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Keys["private"].ZDR || out.Keys["plain"].ZDR {
		t.Errorf("zdr: private=%v plain=%v", out.Keys["private"].ZDR, out.Keys["plain"].ZDR)
	}
}

// A provider's and a model's zdr (P86) survive the database (the remainder
// carries them), and the provider's reaches its models as ProviderZDR.
func TestProviderAndModelZDRSurviveTheDatabase(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	src := `
extensions:
  ext:
    providers:
      or:
        zdr: true
        proxy: {host: openrouter.ai, port: 443, scheme: https}
        provides:
          m1: {upstream: x/m1, type: chat}
      other:
        proxy: {host: api.example.com, port: 443, scheme: https}
        provides:
          m2: {upstream: m2, type: chat, zdr: true}
          m3: {upstream: m3, type: chat}
`
	var in config.Config
	if err := yaml.Unmarshal([]byte(src), &in); err != nil {
		t.Fatal(err)
	}
	if err := Write(ctx, db, &in); err != nil {
		t.Fatal(err)
	}
	out, err := Read(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Finalize(); err != nil {
		t.Fatal(err)
	}
	if m := out.Models["or-m1"]; !m.ProviderZDR {
		t.Errorf("or-m1 lost the provider's zdr: %+v", m)
	}
	if m := out.Models["other-m2"]; !m.ZDR || m.ProviderZDR {
		t.Errorf("other-m2 zdr=%v providerZDR=%v", m.ZDR, m.ProviderZDR)
	}
	if m := out.Models["other-m3"]; m.ZDR || m.ProviderZDR {
		t.Errorf("other-m3 gained zdr")
	}
}
