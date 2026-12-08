package configdb

import (
	"testing"

	"github.com/iodesystems/corrallm/internal/config"
)

// A model's source: has no column of its own; it rides in the model's rest
// blob. Proven here so a later schema change cannot drop it silently.
func TestAModelSourceSurvivesTheDatabase(t *testing.T) {
	in := &config.Config{Providers: map[string]config.LocalProvider{"local": {Models: map[string]config.Model{
		"qwen4": {Cmd: "basalt serve", Source: &config.ModelSource{
			HF: "jesdga/Qwen4-35B-A3B-Basalt", Revision: "85d2c8607e",
			Files: []config.ModelSourceFile{{Path: "Qwen4-35B-A3B-NVFP4.basalt",
				SHA256: "40f7b2c0449eef1bc0d4002776a88d307df57a3ed9e11b0bddf198e9a153dee9"}},
			Watch: []string{"Qwen/Qwen4-35B-A3B"},
		}},
	}}}}
	out := roundTrip(t, in)
	compare(t, in, out)
	got := out.Providers["local"].Models["qwen4"].Source
	if got == nil || got.Files[0].SHA256 == "" || got.Watch[0] != "Qwen/Qwen4-35B-A3B" {
		t.Fatalf("source lost: %+v", got)
	}
}
