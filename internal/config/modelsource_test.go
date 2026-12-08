package config

import (
	"strings"
	"testing"
)

func TestModelSourceValidation(t *testing.T) {
	good := func() *ModelSource {
		return &ModelSource{HF: "jesdga/Qwen4-35B-A3B-Basalt", Revision: "85d2c8607e",
			Files: []ModelSourceFile{{Path: "Qwen4-35B-A3B-NVFP4.basalt",
				SHA256: "40f7b2c0449eef1bc0d4002776a88d307df57a3ed9e11b0bddf198e9a153dee9"}},
			Watch: []string{"Qwen/Qwen4-35B-A3B"}}
	}
	if err := good().validate(); err != nil {
		t.Fatalf("good source refused: %v", err)
	}
	for name, tc := range map[string]struct {
		edit func(*ModelSource)
		want string
	}{
		"repo is a url":    {func(s *ModelSource) { s.HF = "https://huggingface.co/jesdga/x" }, "owner/name"},
		"repo has a quant": {func(s *ModelSource) { s.HF = "unsloth/Qwen3.8-27B-GGUF:UD-Q6_K" }, "owner/name"},
		"bad revision":     {func(s *ModelSource) { s.Revision = "main" }, "commit sha"},
		"short sha256":     {func(s *ModelSource) { s.Files[0].SHA256 = "40f7b2c0" }, "64 lowercase hex"},
		"absolute path":    {func(s *ModelSource) { s.Files[0].Path = "/etc/passwd" }, "relative"},
		"duplicate file":   {func(s *ModelSource) { s.Files = append(s.Files, s.Files[0]) }, "twice"},
		"bad watch":        {func(s *ModelSource) { s.Watch = []string{"Qwen"} }, "watch[0]"},
		"nothing to check": {func(s *ModelSource) { s.Files, s.Watch = nil, nil }, "nothing to check"},
	} {
		s := good()
		tc.edit(s)
		err := s.validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
	}
}

func TestValidateNamesTheModelWithABadSource(t *testing.T) {
	c := &Config{Models: map[string]Model{"local-qwen4": {Cmd: "x", Source: &ModelSource{HF: "nope"}}}}
	err := c.validateModelSources()
	if err == nil || !strings.Contains(err.Error(), `model "local-qwen4"`) {
		t.Fatalf("err = %v", err)
	}
}
