// Package agent is the machine-side half of a multi-host corrallm: a small HTTP
// server that spawns and supervises backends on behalf of a primary daemon.
//
// It is deliberately thin. Everything it does to a process it does through
// internal/host — the same code path the primary uses locally — so there is one
// implementation of "start a backend in its own process group and watch it",
// not two that drift.
//
// What it does NOT do is decide anything. Slot tuning, residency, eviction
// policy and admission all stay on the primary, because they need the tune
// cache, the fair-share ledger and a view of every host. The agent takes an
// already-tuned command string and runs it.
//
// SECURITY: this endpoint executes arbitrary shell commands. That is its
// purpose, not an oversight — the primary sends `sh -c` strings and the agent
// runs them. It is therefore a remote-code-execution surface by design, and a
// token is required unless one is explicitly waived. Treat exposing it exactly
// as you would treat exposing a shell.
package agent

import "github.com/iodesystems/corrallm/internal/gpu"

// Protocol is the agent wire version. The primary sends it on every request and
// the agent rejects a mismatch, because the alternative — a primary spawning
// something an older agent cannot describe or reap — leaves a process running
// that nobody can account for.
const Protocol = 1

// ProtocolHeader carries Protocol on every request.
const ProtocolHeader = "X-Corrallm-Agent-Protocol"

// Hello identifies the machine. The primary uses it to confirm it is talking to
// an agent it understands, and to label the host in the dashboard.
type Hello struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	// Booted is when this agent process started, unix millis. A change means
	// the agent restarted and anything it was supervising is gone.
	Booted int64 `json:"booted"`
	// BuildID is the content hash of this agent's own executable, computed the
	// same way the primary computes it for the binary it serves. It is what
	// self-update actually compares; Version is for humans.
	//
	// Empty when the agent cannot read its own binary, which falls back to the
	// version-string comparison.
	BuildID string `json:"buildId,omitempty"`
}

// DeviceMem is one memory device's measurement.
type DeviceMem struct {
	Name       string `json:"name"`
	TotalBytes int64  `json:"totalBytes"`
	UsedBytes  int64  `json:"usedBytes"`
	FreeBytes  int64  `json:"freeBytes"`
}

// GPUDevice is one card's measurement, with the identity a pool binds to.
//
// Index is the vendor tool's position and is a label only; UUID and PCIBusID
// are what a server's `devices:` selector matches (gpu.Stats.Matches).
type GPUDevice struct {
	DeviceMem
	Index    int    `json:"index"`
	UUID     string `json:"uuid,omitempty"`
	PCIBusID string `json:"pciBusId,omitempty"`
	// ECC reports that this card's memory has ECC enabled (gpu.ECC). False
	// covers "disabled", "not supported" and "could not tell" alike, and is
	// what an agent older than this field sends by omission: every one of
	// them means "weights here can bit-flip", which is the safe reading.
	// omitempty, so a machine without ECC sends exactly the bytes it did
	// before this field existed.
	ECC bool `json:"ecc,omitempty"`
	// UtilPct is the card's compute utilization at the probe, 0..100 (gpu.Stats).
	// Absent when the agent cannot read one, or predates the field.
	UtilPct *int `json:"utilPct,omitempty"`
}

// Capacity is what this machine can actually offer, measured.
//
// Errors are reported rather than zeroed. A zero that means "could not measure"
// is indistinguishable from a zero that means "nothing left", and the primary
// treats capacity as a declared budget anyway — this only auto-fills and
// drift-guards, so an honest absence is strictly better than a confident lie.
type Capacity struct {
	GPU       *DeviceMem `json:"gpu,omitempty"`
	GPUError  string     `json:"gpuError,omitempty"`
	Host      *DeviceMem `json:"host,omitempty"`
	HostError string     `json:"hostError,omitempty"`
	// PerProcess reports whether this machine can attribute memory to a single
	// process group. False on macOS, which has no nvidia-smi equivalent.
	//
	// The primary needs to be TOLD this rather than discover it, because the
	// consequence is silent: with no per-process measurement a model never gets
	// a tuning profile, so "reserve the whole pool for one spawn, then measure"
	// never reaches the measuring part and the host quietly becomes a
	// one-model-at-a-time box.
	PerProcess bool `json:"perProcess"`
	// Unified reports that GPU and Host above describe the SAME physical memory
	// (Apple silicon), not two independent devices.
	//
	// Also told rather than inferred, and for the same reason: the primary sees
	// two non-zero measurements either way, and treating a shared pool as two
	// declares the machine's memory twice. Pool budgets are checked
	// independently, so nothing downstream can notice the overcount — it
	// surfaces as an OOM on a host that, being macOS, also cannot measure the
	// footprint that would have shown the drift.
	//
	// Absent on an agent older than this field, which yields false and the
	// previous two-pool behavior — wrong on a Mac, but no worse than the
	// version that agent was enrolled by.
	Unified bool `json:"unified,omitempty"`
	// GPUs is EVERY card this machine can see, in the vendor tool's order —
	// the same list gpu.ProbeAll gives a local server.
	//
	// GPU above is the FIRST of them and is kept unchanged for primaries older
	// than this field. On a two-card box it is whichever card sits on the lowest
	// PCI bus, which is not an identity: a primary that charged it to the
	// server's device pool billed a 10 GiB card's usage against a 32 GiB pool.
	// With this list the primary resolves each pool to its card by the
	// server's `devices:` selectors, exactly as it does for a local server.
	//
	// Absent from an agent older than this field; the primary then keeps the
	// single-GPU arithmetic it always had.
	GPUs []GPUDevice `json:"gpus,omitempty"`
	// MeasuredAt is when the agent STARTED this probe, in unix milliseconds on
	// the agent's clock. Readings reach the primary by two routes — the
	// heartbeat and a direct fetch after a backend exits (RemoteHost) — and a
	// heartbeat probed before the exit can land after the fresh fetch. Without
	// an order, that stale reading puts the exited backend's memory back as
	// foreign use and the next admit fails for up to a heartbeat interval.
	// Zero from an agent older than this field: always accepted.
	MeasuredAt int64 `json:"measuredAt,omitempty"`
	// HostECC reports that system RAM is ECC-protected (sysmem.HostECC). Same
	// reading as GPUDevice.ECC: absent and false both mean "no ECC".
	HostECC bool `json:"hostEcc,omitempty"`
}

// DeviceStats returns GPUs in the form gpu.Select matches against, so a
// server's `devices:` selectors resolve against an agent's cards through the
// same code as against a local probe. Nil when the agent sent no list.
func (c Capacity) DeviceStats() []gpu.Stats {
	if len(c.GPUs) == 0 {
		return nil
	}
	const mib = 1024 * 1024
	out := make([]gpu.Stats, 0, len(c.GPUs))
	for _, d := range c.GPUs {
		out = append(out, gpu.Stats{
			Index: d.Index, UUID: d.UUID, PCIBusID: d.PCIBusID, Name: d.Name,
			TotalMiB: int(d.TotalBytes / mib), UsedMiB: int(d.UsedBytes / mib), FreeMiB: int(d.FreeBytes / mib),
			UtilPct: d.UtilPct,
		})
	}
	return out
}

// ECCByUUID maps each reported card's uuid to its ECC flag. Nil when the agent
// sent no per-card list.
func (c Capacity) ECCByUUID() map[string]bool {
	if len(c.GPUs) == 0 {
		return nil
	}
	out := make(map[string]bool, len(c.GPUs))
	for _, d := range c.GPUs {
		if d.UUID != "" {
			out[d.UUID] = d.ECC
		}
	}
	return out
}

// StartRequest asks the agent to run one backend.
type StartRequest struct {
	// Key is the primary's process identity for this backend. The agent stores
	// it verbatim and hands it back in List, which is what lets a reconnecting
	// primary match what it believes is running against what actually is.
	Key string `json:"key"`
	// Model is for diagnostics only.
	Model string `json:"model"`
	// Cmd is the shell string, ALREADY tuned by the primary.
	Cmd string `json:"cmd"`
	// ConfigCmd is the command as CONFIGURED, before ${tool:} expansion and
	// slot tuning. Stored and reported back verbatim: it is what a restarted
	// primary compares against its current config to decide whether this
	// backend is still the model it would spawn (adopt) or a stale one (reap).
	// Cmd cannot answer that — tuning rewrites it on every spawn.
	ConfigCmd string `json:"configCmd,omitempty"`
	// Port is the loopback port the backend serves on. A restarted agent only
	// adopts a recorded backend that still answers there.
	Port int `json:"port,omitempty"`
	// Scratch is the model's scratch dirs (host.Spec.Scratch), emptied here
	// before the spawn and after the backend exits.
	Scratch []string `json:"scratch,omitempty"`
}

// Backend is one supervised process group as the agent sees it.
type Backend struct {
	ID    string `json:"id"`
	Key   string `json:"key"`
	Model string `json:"model"`
	Cmd   string `json:"cmd"`
	// ConfigCmd and Port echo the StartRequest; see there. Empty from an
	// agent older than these fields, which a primary must treat as "cannot
	// verify" — and therefore never adopt.
	ConfigCmd string `json:"configCmd,omitempty"`
	Port      int    `json:"port,omitempty"`
	Alive     bool   `json:"alive"`
	Exited    bool   `json:"exited"`
	Err       string `json:"err,omitempty"`
	Started   int64  `json:"started"` // unix millis
	// MemoryMiB is the group's device memory, or -1 when this machine cannot
	// attribute memory per process (macOS has no nvidia-smi equivalent).
	MemoryMiB int `json:"memoryMiB"`
	// MemoryByDevice is the same footprint split by card: device uuid → MiB
	// the group holds there. A card the group holds nothing on is absent.
	//
	// It is what lets the primary measure a model per card on an agent the way
	// it does on a local server (host.Handle.MemoryOnMiB). Null — never an
	// empty object — when this machine cannot attribute per device, and absent
	// from an agent older than this field; both mean "cannot attribute", and
	// the primary falls back to MemoryMiB. Hence no omitempty: an empty object
	// is a real answer ("no memory on any card"). required:"false" and
	// nullable:"true" keep the primary's heartbeat validation accepting the
	// absent and null forms; without them it refused every older agent's beat
	// with a 422.
	MemoryByDevice map[string]int `json:"memoryByDevice" required:"false" nullable:"true"`
	// LastSeq is the highest log sequence number available, so a reconnecting
	// primary knows how far behind it is.
	LastSeq int64 `json:"lastSeq"`
}

// SignalRequest asks for a stop.
type SignalRequest struct {
	// Sig is "term" or "kill".
	Sig string `json:"sig"`
}

// LogLine is one captured output line with its sequence number.
//
// The sequence number is the whole point of this being more than a byte stream.
// llama.cpp prints its context size, slot count and KV size in the first couple
// of seconds; the primary parses those to build a model's tuning profile. If a
// control-plane blip loses that window, the model has no profile and cannot
// tune until it has been spawned twice more. `from` lets a reconnecting primary
// replay exactly what it missed.
type LogLine struct {
	Seq  int64  `json:"seq"`
	Line string `json:"line"`
}

// Heartbeat is an agent reporting in to its primary.
//
// The agent initiates this, not the primary. The agent is the side that knows
// it is alive, may sit behind NAT, and may move between networks — so requiring
// the primary to reach IN for liveness would make the common laptop topology
// look permanently down.
type Heartbeat struct {
	// Server is the `servers:` key this agent believes it backs. The primary
	// matches it against config, so an agent pointed at the wrong name is
	// rejected rather than silently accepted as some other host.
	Server string `json:"server"`
	Hello  Hello  `json:"hello"`
	// Backends is what the agent currently supervises, so the primary can
	// reconcile against what it believes is resident without a second call.
	Backends []Backend `json:"backends"`
	// Endpoints is where this agent is reachable RIGHT NOW, recomputed every
	// beat rather than remembered from enrollment.
	//
	// Enrollment used to be the only time these were reported, which froze a
	// machine at whatever addresses it had the moment it attached. A laptop is
	// the case that breaks: join a VPN, move to another network, take a new
	// DHCP lease, and the primary is left dialling addresses that no longer
	// exist with nothing able to correct it. The agent is the only party that
	// can see its own interfaces, and it already sends a message every ten
	// seconds, so the address list belongs in that message.
	//
	// It also makes a dynamic port work: bind :0, and the port the OS actually
	// chose arrives here instead of having to be agreed in advance.
	//
	// Empty from an agent older than this field, which the primary treats as
	// "nothing to say" and leaves the stored endpoints alone.
	Endpoints []string `json:"endpoints,omitempty"`
	// Capacity is what this machine has RIGHT NOW, not what it had when it
	// enrolled.
	//
	// The agent has always measured this and exposed it at /agent/v1/capacity,
	// and nothing ever called that route — so the primary's picture of an
	// attached host was frozen at enrolment-time totals with no live usage at
	// all. That is how a Mac can sit at 39 GB wired while the scheduler believes
	// the only thing consuming memory there is what it placed itself.
	//
	// It matters most where corrallm is NOT the only tenant: a laptop runs a
	// browser and an IDE, and a budget derived purely from a static reserve
	// over-commits by however much the rest of the machine happens to be using.
	Capacity *Capacity `json:"capacity,omitempty"`
}

// HeartbeatAck is the primary's reply.
type HeartbeatAck struct {
	// OK is false when the primary refused the beat because the protocols
	// differ. The rest of the ack is still filled in, because it is exactly
	// what that agent needs to update itself out of the mismatch.
	OK bool `json:"ok"`
	// Protocol is the primary's agent protocol. A difference is the ONLY
	// thing that makes an agent replace itself (see maybeSelfUpdate). Zero
	// from a primary older than this field.
	Protocol int `json:"protocol,omitempty"`
	// Version is what the primary is running. An agent compares it against its
	// own and updates itself when they differ AND it is idle — which is what
	// makes iterating on agent code possible without walking to every machine.
	Version string `json:"version"`
	// UpdateURL is where this agent's platform binary lives on the primary.
	// Sent by the primary so the agent needs no knowledge of the layout.
	UpdateURL string `json:"updateUrl"`
	// IntervalSeconds is how often the primary wants to hear from this agent.
	// Sent so the cadence is the primary's decision and can change without
	// redeploying every agent.
	IntervalSeconds int `json:"intervalSeconds"`
	// BuildID identifies the BINARY the primary would hand this agent — a short
	// content hash of the file at UpdateURL.
	//
	// Version alone cannot drive self-update, because an untagged build stamps
	// "dev" on both sides and the comparison says "already current" no matter
	// how far apart they are. That is the normal state during development, when
	// shipping a change to an attached machine matters most. A content hash
	// differs whenever the bytes differ and matches whenever they do not, so it
	// both triggers and terminates correctly.
	//
	// Empty when the primary serves no binary for this agent's platform, which
	// falls back to the version-string comparison.
	BuildID string `json:"buildId,omitempty"`
}

// EnrollRequest is a machine asking to attach itself.
//
// It carries what the primary would otherwise have to be told by hand: what the
// machine is, and how much memory it actually has. Sizing a server from the
// agent's own probe is the difference between "run this command" and "run this
// command, then go and write a pools block".
type EnrollRequest struct {
	// Server is the name to claim. Ignored when the enrollment token already
	// names one — a token minted for "mac1" may only become mac1.
	Server   string   `json:"server"`
	Hello    Hello    `json:"hello"`
	Capacity Capacity `json:"capacity"`
	// Endpoints are the addresses this agent believes it is reachable at. It
	// knows its own interfaces; the primary knows which of them it can use.
	Endpoints []string `json:"endpoints"`
}

// EnrollResponse hands back the long-lived credential.
type EnrollResponse struct {
	Server string `json:"server"`
	// Token is the per-server agent token, from here on presented on every
	// heartbeat. Shown once; the primary stores it in config.
	Token string `json:"token"`
	// Pools is what the primary decided this server offers, echoed so the agent
	// can log what it was enrolled as.
	Pools map[string]string `json:"pools"`
}
