package proxy

import (
	"net/http"
	"strconv"
)

// Timing headers corrallm adds to every proxied response.
//
// They exist so a caller can subtract corrallm's own overhead from its wall
// clock and be left with the model's execution time. That subtraction is the
// only way to benchmark on a box that is also serving real traffic: without it
// a probe's "wall time" moves with the queue depth of whatever else is running,
// and the resulting numbers describe the neighbours rather than the model.
//
// Deliberately NOT a total-execution header. They are written from
// ModifyResponse, which is the last moment a streaming response can still
// accept headers — the body has not been streamed yet, so its duration is
// unknown. A client computes execution as (its own total) − queued − load,
// which works identically for streamed and buffered responses.
const (
	// HeaderQueuedMS is time blocked in admission control, summed across every
	// backend the request queued on before one admitted it.
	HeaderQueuedMS = "X-Corrallm-Queued-Ms"
	// HeaderLoadMS is time spent waiting for a backend to become resident —
	// a cold spawn and its health wait. Zero when the model was already up.
	HeaderLoadMS = "X-Corrallm-Load-Ms"
	// HeaderTTFBMS is time from dispatching upstream to its response headers.
	// Unlike the other two this IS execution: it is the model's prompt-eval
	// latency, offered so a caller can separate that from generation.
	HeaderTTFBMS = "X-Corrallm-Upstream-Ttfb-Ms"
	// HeaderTranscodeMS is time corrallm spent converting an upload into a
	// format the backend can read (P35). Zero on every request that arrived
	// in an accepted format, which is nearly all of them.
	//
	// Its own header rather than a share of the others, for the reason the
	// whole set exists. A transcode is neither queueing nor loading nor
	// execution: it is corrallm's own CPU, it scales with the length of the
	// audio and not with the model, and folded into loadMS it would make a
	// bench read a 20-second ffmpeg as a slow backend.
	HeaderTranscodeMS = "X-Corrallm-Transcode-Ms"

	// HeaderGroupDenied names a priority group the credential asked for and did
	// not get. The request is still served, in the key's own group.
	//
	// Set because the alternative is a silent downgrade: a caller whose
	// escalation is refused — a revoked permission, a renamed group, a typo —
	// otherwise sees a normally-served request that is quietly slower under
	// load, with nothing anywhere saying why. Absent on every request that got
	// what it asked for.
	HeaderGroupDenied = "X-Corrallm-Group-Denied"

	// HeaderRequested is the model name the caller asked for (a model, an
	// alias or a lane), as it appears in activity.requested. Set on every
	// inference reply, refusals included.
	HeaderRequested = "X-Corrallm-Requested"
	// HeaderServed is the model that answered, as it appears in
	// activity.served: for a lane, the member whose response this is. Set from
	// ModifyResponse of the upstream that answered, so a member that refused
	// and was spilled past never names itself. Absent when no model answered
	// (a refusal corrallm wrote itself, a transport error).
	//
	// The reply body's `model` is whatever the upstream wrote and is left
	// alone; this header is corrallm's statement, not the backend's.
	HeaderServed = "X-Corrallm-Served"
	// HeaderServedDigest identifies WHAT answered beyond the model's name:
	// "sha256:<16 hex>" of the served backend's command (which pins the tool
	// build) and the path, size and mtime of the model files on it, or of a
	// remote upstream's URL and model (proc.CmdDigest, proc.UpstreamDigest).
	// Set exactly when HeaderServed is, and stored as activity.served_digest,
	// so an audit can trace a request to the build and weights that served it.
	HeaderServedDigest = "X-Corrallm-Served-Digest"
	// HeaderSlot is the llama.cpp slot the reply runs on, "<instance>/<id_slot>"
	// (split on the LAST "/"): instance is the backend process, so the value is
	// unique across backends and hosts and changes when the backend restarts.
	// Set only for a model with slotAffinity or slotAwareDequeue, and only when
	// the slot is known before the reply starts (corrallm chose it or the
	// caller sent id_slot). Informational: no client is required to read it;
	// one running many sessions may use it to keep a request queued per slot,
	// so a freed slot has a turn of its own conversation waiting.
	HeaderSlot = "X-Corrallm-Slot"
)

// setTimingHeaders stamps the breakdown onto a response.
//
// Always set, including the zeros: a caller that has to distinguish "no queue"
// from "this corrallm is too old to report" needs the header's presence to mean
// something, and an omitted-when-zero header makes those two cases identical.
func setTimingHeaders(h http.Header, queuedMS, loadMS, ttfbMS, transcodeMS int64) {
	h.Set(HeaderQueuedMS, strconv.FormatInt(queuedMS, 10))
	h.Set(HeaderLoadMS, strconv.FormatInt(loadMS, 10))
	h.Set(HeaderTTFBMS, strconv.FormatInt(ttfbMS, 10))
	h.Set(HeaderTranscodeMS, strconv.FormatInt(transcodeMS, 10))
}
