package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// A key's zdr round-trips through YAML, and a key without it stays a bare
// string.
func TestKeyPolicyZDRYAML(t *testing.T) {
	var k KeyPolicy
	if err := yaml.Unmarshal([]byte("{default: batch, zdr: true}"), &k); err != nil {
		t.Fatal(err)
	}
	if !k.ZDR || k.Group != "batch" || k.Allow["zdr"] {
		t.Fatalf("parsed %+v", k)
	}
	b, err := yaml.Marshal(k)
	if err != nil {
		t.Fatal(err)
	}
	var back KeyPolicy
	if err := yaml.Unmarshal(b, &back); err != nil || !back.ZDR {
		t.Fatalf("round trip %q: %+v %v", b, back, err)
	}
	if b, _ := yaml.Marshal(KeyPolicy{Group: "batch"}); string(b) != "batch\n" {
		t.Errorf("plain key marshals as %q", b)
	}
}

// A child of a ZDR key runs under ZDR, whatever its own flag says; a child
// may add ZDR under a parent without it.
func TestChildInheritsZDR(t *testing.T) {
	c := &Config{
		PriorityGroups: map[string]PriorityGroup{"default": {Weight: 1}},
		Keys: map[string]KeyPolicy{
			"zdr-parent":   {Group: "default", ZDR: true},
			"plain-parent": {Group: "default"},
		},
	}
	minted := map[string]IssuedKey{
		"ck-a":     {Parent: "zdr-parent"},
		"ck-b":     {Parent: "plain-parent", Policy: KeyPolicy{ZDR: true}},
		"ck-c":     {Parent: "plain-parent"},
		"ck-admin": {Policy: KeyPolicy{Group: "default", ZDR: true}},
		"ck-d":     {Parent: "ck-admin"},
	}
	issued := func(k string) (IssuedKey, bool) { v, ok := minted[k]; return v, ok }
	for key, want := range map[string]bool{"zdr-parent": true, "plain-parent": false,
		"ck-a": true, "ck-b": true, "ck-c": false, "ck-admin": true, "ck-d": true} {
		if got := c.ResolveCallerWith(key, issued).ZDR; got != want {
			t.Errorf("%s: zdr = %v, want %v", key, got, want)
		}
	}
}
