package store

// KV-admission telemetry (P89): what each request on a model with kvPool was
// charged at admission against what it used, and who the pool hurt.
//
// activity_kv is one row per request that was charged. A SIDE TABLE for the
// reason activity_cache is one (cache.go): a column on activity is a rewrite
// of a 9 GB table. Numeric only, so it is written under ZDR too (the row
// names no payload); it is pruned with the activity rows (PruneActivity).
const kvSchema = `CREATE TABLE IF NOT EXISTS activity_kv (
  activity_id     INTEGER PRIMARY KEY, -- activity.id
  ts              INTEGER NOT NULL,
  served          TEXT    NOT NULL,
  charged         INTEGER NOT NULL,    -- tokens charged at admission (the last attempt's)
  prompt_est      INTEGER NOT NULL,    -- prompt part: prev_ctx + body growth when prev_body_bytes > 0 and used_prev, else max(body_est, prev_ctx)
  body_est        INTEGER NOT NULL,    -- body bytes / bytes-per-token estimate
  prev_ctx        INTEGER NOT NULL DEFAULT 0, -- previous turn's prompt + completion; 0 = none
  used_prev       INTEGER NOT NULL DEFAULT 0, -- 1: prev_ctx set the prompt figure
  reserve         INTEGER NOT NULL,    -- output reserve part
  max_tokens      INTEGER NOT NULL DEFAULT 0, -- the request's own max_tokens; 0 = none sent
  uncapped        INTEGER NOT NULL,    -- prompt_est + reserve before the contextPerRequest cap
  capped          INTEGER NOT NULL DEFAULT 0, -- 1: charged was cut to contextPerRequest
  body_bytes      INTEGER NOT NULL DEFAULT 0,
  prompt_tokens   INTEGER NOT NULL DEFAULT 0, -- backend-reported
  completion_tokens INTEGER NOT NULL DEFAULT 0,
  overshoot       INTEGER,             -- prompt + completion - charged; NULL: no usage reported
  hold_ms         INTEGER NOT NULL DEFAULT 0, -- time the KV pool held it (attempts on the logged backend)
  kv_full         TEXT    NOT NULL DEFAULT 'none', -- none | retried-ok | retried-failed | mid-stream
  cap_requested   INTEGER NOT NULL DEFAULT 0, -- backend refused: the request's size; 0 = not refused
  cap_limit       INTEGER NOT NULL DEFAULT 0  -- ... and the window it was refused against
)`

// KV outcomes of the backend's "Context size has been exceeded." failure.
const (
	KVFullNone          = "none"
	KVFullRetriedOK     = "retried-ok"     // failed before any byte, re-queued once, then served
	KVFullRetriedFailed = "retried-failed" // failed again after the re-queue
	KVFullMidStream     = "mid-stream"     // a stream had started: passed through, no retry
)

// KVRow is one activity_kv row.
type KVRow struct {
	ActivityID       int64  `json:"activityId"`
	TS               int64  `json:"ts"`
	Served           string `json:"served"`
	Charged          int    `json:"charged"`
	PromptEst        int    `json:"promptEst"`
	BodyEst          int    `json:"bodyEst"`
	PrevCtx          int    `json:"prevCtx"`
	UsedPrev         bool   `json:"usedPrev"`
	PrevBodyBytes    int    `json:"prevBodyBytes"` // previous turn's body size; 0 = unknown
	Reserve          int    `json:"reserve"`
	MaxTokens        int    `json:"maxTokens"`
	Uncapped         int    `json:"uncapped"`
	Capped           bool   `json:"capped"`
	BodyBytes        int    `json:"bodyBytes"`
	PromptTokens     int    `json:"promptTokens"`
	CompletionTokens int    `json:"completionTokens"`
	// Measured is true when the backend reported usage; Overshoot is
	// prompt + completion - charged then (negative: the charge was too high).
	Measured  bool   `json:"measured"`
	Overshoot int    `json:"overshoot"`
	HoldMS    int64  `json:"holdMs"`
	KVFull    string `json:"kvFull"`
	CapReq    int    `json:"capRequested"`
	CapLimit  int    `json:"capLimit"`
}

// SetUsage fills the actual-usage fields and the overshoot from the reply's
// token counts. No usage (both 0) leaves the overshoot unmeasured.
func (k *KVRow) SetUsage(prompt, completion int) {
	k.PromptTokens, k.CompletionTokens = prompt, completion
	k.Measured = prompt+completion > 0
	if k.Measured {
		k.Overshoot = prompt + completion - k.Charged
	}
}

// insertKV writes the KV row of activity id.
func (s *Store) insertKV(id, ts int64, served string, k *KVRow) error {
	var over any
	if k.Measured {
		over = k.Overshoot
	}
	kvFull := k.KVFull
	if kvFull == "" {
		kvFull = KVFullNone
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO activity_kv (activity_id, ts, served, charged, prompt_est, body_est, prev_ctx, used_prev, reserve, max_tokens, uncapped, capped, body_bytes, prompt_tokens, completion_tokens, overshoot, hold_ms, kv_full, cap_requested, cap_limit, prev_body_bytes)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, ts, served, k.Charged, k.PromptEst, k.BodyEst, k.PrevCtx, boolInt(k.UsedPrev), k.Reserve, k.MaxTokens,
		k.Uncapped, boolInt(k.Capped), k.BodyBytes, k.PromptTokens, k.CompletionTokens, over, k.HoldMS, kvFull,
		k.CapReq, k.CapLimit, k.PrevBodyBytes)
	return err
}

// KVRows returns the KV rows in [fromMS, toMS) for one model ("" = all),
// oldest first.
func (s *Store) KVRows(model string, fromMS, toMS int64) ([]KVRow, error) {
	q := `SELECT activity_id, ts, served, charged, prompt_est, body_est, prev_ctx, used_prev, reserve, max_tokens, uncapped, capped, body_bytes, prompt_tokens, completion_tokens, overshoot, hold_ms, kv_full, cap_requested, cap_limit, prev_body_bytes
	      FROM activity_kv WHERE ts >= ? AND ts < ?`
	args := []any{fromMS, toMS}
	if model != "" {
		q += ` AND served = ?`
		args = append(args, model)
	}
	rows, err := s.db.Query(q+` ORDER BY ts, activity_id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []KVRow
	for rows.Next() {
		var k KVRow
		var usedPrev, capped int
		var over *int
		if err := rows.Scan(&k.ActivityID, &k.TS, &k.Served, &k.Charged, &k.PromptEst, &k.BodyEst, &k.PrevCtx, &usedPrev,
			&k.Reserve, &k.MaxTokens, &k.Uncapped, &capped, &k.BodyBytes, &k.PromptTokens, &k.CompletionTokens, &over,
			&k.HoldMS, &k.KVFull, &k.CapReq, &k.CapLimit, &k.PrevBodyBytes); err != nil {
			return nil, err
		}
		k.UsedPrev, k.Capped = usedPrev != 0, capped != 0
		if over != nil {
			k.Measured, k.Overshoot = true, *over
		}
		out = append(out, k)
	}
	return out, rows.Err()
}
