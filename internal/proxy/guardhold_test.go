package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An event split across two Writes is one event: messagesGuardWriter holds
// the partial event in held until its "\n\n" arrives, then dispatches it
// whole. A tool_use start cut inside its JSON payload and a delta cut
// inside the "\n\n" delimiter must therefore not leak half-parsed, must
// start (and stay in) the hold, and must come out at message_stop byte for
// byte as an unsplit feed.
func TestMessagesGuardWriterSplitEventAcrossWrites(t *testing.T) {
	rec := httptest.NewRecorder()
	checks := 0
	g := &messagesGuardWriter{ResponseWriter: rec, check: func(string) []guardVerdict {
		checks++
		return nil
	}}
	g.Header().Set("Content-Type", "text/event-stream")
	g.WriteHeader(http.StatusOK)

	prefix := evStart + evTextStart + evTextDelta + evTextStop
	for _, ev := range []string{evStart, evTextStart, evTextDelta, evTextStop} {
		if _, err := g.Write([]byte(ev)); err != nil {
			t.Fatal(err)
		}
	}
	if rec.Body.String() != prefix {
		t.Fatalf("text before the hold = %q, want %q", rec.Body.String(), prefix)
	}

	// Cut the tool_use start inside the JSON payload, in the middle of
	// the tool name: the first fragment has no "\n\n" to dispatch on.
	cut := strings.Index(evToolStart, `"name":"shell"`) + len(`"name":"sh`)
	if cut <= 0 || cut >= len(evToolStart) {
		t.Fatalf("no split point inside evToolStart: cut = %d", cut)
	}
	if _, err := g.Write([]byte(evToolStart[:cut])); err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != prefix || len(g.held) != cut {
		t.Errorf("first fragment leaked or was not held: out = %q, held = %d bytes", rec.Body.String(), len(g.held))
	}
	if _, err := g.Write([]byte(evToolStart[cut:])); err != nil {
		t.Fatal(err)
	}
	// Reassembled, the event is a tool_use start: it opens the hold, so
	// nothing new goes out.
	if rec.Body.String() != prefix || len(g.events) != 1 {
		t.Errorf("reassembled tool_use start was not held whole: out = %q, held events = %d", rec.Body.String(), len(g.events))
	}

	// Cut the following delta inside the "\n\n" delimiter: the first
	// fragment ends with a single "\n".
	if _, err := g.Write([]byte(evToolDelta[:len(evToolDelta)-1])); err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != prefix || len(g.held) != len(evToolDelta)-1 {
		t.Errorf("delimiter split leaked or was not held: out = %q, held = %d bytes", rec.Body.String(), len(g.held))
	}
	if _, err := g.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != prefix || len(g.events) != 2 {
		t.Errorf("delimiter-completed delta was not held whole: out = %q, held events = %d", rec.Body.String(), len(g.events))
	}

	if _, err := g.Write([]byte(evAfter)); err != nil {
		t.Fatal(err)
	}
	g.finish()
	want := prefix + evToolStart + evToolDelta + evAfter
	if rec.Body.String() != want {
		t.Errorf("split stream = %q, want unsplit %q", rec.Body.String(), want)
	}
	if checks != 1 || g.Refused != nil {
		t.Errorf("checks = %d, refused = %v: the held call was not judged once at release", checks, g.Refused)
	}
}
