import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Box,
  Button,
  Chip,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  Tooltip,
  Typography,
} from '@mui/material'
import { graphql } from '@/gql'
import { gqlClient } from '@/gqlClient'
import { Name, Panel } from '@/Panel'
import { C } from '@/theme'
import { fmtDuration, fmtInt } from '@/format'
import { useReadOnly } from '@/auth'

// Live in-flight requests. The activity log holds only FINISHED requests, so a
// long completion, a cold load, or a request queued behind a saturated backend
// shows up nowhere until it ends — exactly when you stop caring. This is the
// live half, shown on both Overview and Activity so neither view lies about an
// idle-looking box that is actually working.

const ActiveDoc = graphql(/* GraphQL */ `
  query ActiveRequests {
    corrallm {
      activeRequests {
        requests {
          id
          served
          backend
          group
          key
          sourceIp
          path
          streaming
          state
          startedAt
          elapsedMs
          retryable
          bytesOut
          chunks
        }
      }
    }
  }
`)

// cancelRequest aborts one live request wherever it is — queued, cold-loading
// or mid-stream.
const CancelDoc = graphql(/* GraphQL */ `
  mutation CancelRequest($id: Long!) {
    corrallm {
      cancelRequest(body: { id: $id }) {
        ok
        message
      }
    }
  }
`)

// Room for about five rows plus the header, so an empty queue and a busy one
// occupy the same space.
const QUEUE_MIN_HEIGHT = 260

function stateColor(s: string): 'default' | 'info' | 'warning' | 'success' {
  switch (s) {
    case 'queued':
      return 'warning'
    case 'loading':
      return 'info'
    case 'streaming':
      return 'success'
    default:
      return 'default'
  }
}

const STATE_HINT: Record<string, string> = {
  queued: 'waiting for an admission slot',
  loading: 'holds a slot, waiting for the backend to become ready',
  streaming: 'proxying to/from the backend',
}

/**
 * `compact` drops the four columns that answer "where exactly": backend, group,
 * source IP and path. On Traffic this table is a HEADER — "who is being served
 * right now", read in a glance above everything the page is actually about —
 * and four more columns there push the model and the elapsed time off the fold,
 * which is the burial the whole rework exists to undo. The Overview keeps the
 * full table: that page IS the live view, so it is the one that should answer
 * the follow-up question without a click.
 */
export function ActiveRequests({ compact = false }: { compact?: boolean } = {}) {
  const q = useQuery({
    queryKey: ['active'],
    queryFn: () => gqlClient.request(ActiveDoc),
    // Live view: SSE ('changed') invalidates it on every state transition; this
    // poll only covers a dropped event.
    refetchInterval: 3000,
  })

  // Elapsed must keep counting between refetches — a frozen duration on a
  // 4-minute completion reads as a hung UI. Tick locally off startedAt.
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(t)
  }, [])

  const qc = useQueryClient()
  const readOnly = useReadOnly()
  const cancel = useMutation({
    mutationFn: (id: string) => gqlClient.request(CancelDoc, { id }),
    onSettled: () => qc.invalidateQueries({ queryKey: ['active'] }),
  })

  const rows = q.data?.corrallm.activeRequests?.requests ?? []
  // AN EMPTY LIST AND AN UNANSWERED QUESTION ARE NOT THE SAME PANEL. Until this
  // query returns, `rows` is `[]` for want of anything else — and the panel was
  // reading that as the news, badging a confident 0 and saying "Idle — no
  // requests in flight" about a box it had not yet asked. That is the one claim
  // this panel exists to make, and it was making it first and checking after.
  const answered = q.data != null

  return (
    <Panel
      title={compact ? 'Active sessions' : 'Active requests'}
      badge={
        <Chip
          size="small"
          color={rows.length ? 'success' : 'default'}
          variant={rows.length ? 'filled' : 'outlined'}
          // A faint dash, not a 0: the count is the thing that has not arrived.
          label={answered ? rows.length : '—'}
        />
      }
      subtitle={
        q.error
          ? 'no answer'
          : !answered
            ? 'not in yet'
            : rows.length
              ? 'Being served right now'
              : 'nothing in flight'
      }
      // What Cancel costs, on the panel rather than on 30 identical buttons or in
      // a tooltip nobody hovers: every Lenny run so far has left this control
      // alone because the row does not say whose request it is ending. In the
      // note, not the subtitle — the header clips, and the clause it would take
      // is the one that says what the caller gets.
      note={
        rows.length ? (
          'Cancel ends a request; its caller gets an error.'
        ) : undefined
      }
      flush={answered && !q.error}
    >
      {/* Stable height: the panel never shrinks when the queue drains, so the
          page under it does not jump. */}
      <Box sx={{ minHeight: QUEUE_MIN_HEIGHT }}>
      {q.error ? (
        <Typography variant="body2" sx={{ color: C.warn }}>
          This box did not answer, so nothing here is current — it may still be serving:{' '}
          {String(q.error)}
        </Typography>
      ) : !answered ? (
        <Typography variant="body2" sx={{ color: C.textFaint }}>
          Asking this box what it is serving. Not an empty list — an unanswered question.
        </Typography>
      ) : (
        <TableContainer>
          <Table
            size="small"
            sx={{ tableLayout: 'fixed', '& .MuiTableCell-root': { whiteSpace: 'nowrap' } }}
          >
            <TableHead>
              <TableRow>
                <TableCell align="right" sx={{ width: 90 }}>Elapsed</TableCell>
                <TableCell sx={{ width: 110 }}>State</TableCell>
                <TableCell sx={{ width: 300 }}>Served</TableCell>
                {!compact && <TableCell sx={{ width: 160 }}>Backend</TableCell>}
                {/* GROUP, not "Lane". The cell is `r.group` — the caller's
                    priority group. A lane is a different object in this product
                    (plan.md §3: a named, ordered fallback list over models), and
                    it is on screen at the same time in the Lanes panel, so the
                    old header taught a meaning that is wrong two panels away. */}
                {!compact && <TableCell sx={{ width: 120 }}>Group</TableCell>}
                <TableCell sx={{ width: 160 }}>Key</TableCell>
                {!compact && <TableCell sx={{ width: 130 }}>Source</TableCell>}
                {!compact && <TableCell sx={{ width: 200 }}>Path</TableCell>}
                {/* Live output size. A reply still growing at tens of thousands
                    of chunks is not slow, it is looping — the distinction the
                    metadata-only view could not make. */}
                <TableCell align="right" sx={{ width: 110 }}>Output (chunks)</TableCell>
                <TableCell align="right" sx={{ width: 90 }} />
              </TableRow>
            </TableHead>
            <TableBody>
              {rows.length === 0 && (
                <TableRow>
                  <TableCell colSpan={compact ? 6 : 10} sx={{ color: C.textFaint }}>
                    Queue empty — no requests in flight.
                  </TableCell>
                </TableRow>
              )}
              {rows.map((r) => {
                const started = Date.parse(r.startedAt)
                const elapsed = Number.isFinite(started)
                  ? Math.max(0, now - started)
                  : Number(r.elapsedMs)
                return (
                  <TableRow key={r.id}>
                    <TableCell align="right">{fmtDuration(elapsed)}</TableCell>
                    <TableCell>
                      <Tooltip title={STATE_HINT[r.state] ?? ''}>
                        <Chip size="small" label={r.state} color={stateColor(r.state)} />
                      </Tooltip>
                    </TableCell>
                    <TableCell>
                      <Name max={150}>{r.served}</Name>
                      {r.streaming && (
                        <Chip size="small" variant="outlined" label="stream" sx={{ ml: 0.5 }} />
                      )}
                      {r.retryable && (
                        <Tooltip title="The caller volunteered this request for preemption: a higher-priority request may take its slot. A request can only widen this, never opt out.">
                          <Chip size="small" variant="outlined" label="retryable" sx={{ ml: 0.5 }} />
                        </Tooltip>
                      )}
                    </TableCell>
                    {!compact && <TableCell>{r.backend ? <Name max={150}>{r.backend}</Name> : '—'}</TableCell>}
                    {!compact && <TableCell>{r.group ? <Name max={110}>{r.group}</Name> : '—'}</TableCell>}
                    <TableCell>{r.key ? <Name max={150}>{r.key}</Name> : '—'}</TableCell>
                    {!compact && (
                      <TableCell sx={{ fontFamily: 'monospace' }}>{r.sourceIp || '—'}</TableCell>
                    )}
                    {!compact && <TableCell>{r.path ? <Name max={190}>{r.path}</Name> : '—'}</TableCell>}
                    <TableCell align="right" sx={{ fontVariantNumeric: 'tabular-nums' }}>
                      <Tooltip
                        title={`${fmtInt(Number(r.bytesOut))} bytes relayed so far. For a streamed reply the chunk count is roughly the tokens generated — a normal answer is hundreds to a few thousand.`}
                      >
                        <span>{fmtInt(Number(r.chunks))}</span>
                      </Tooltip>
                    </TableCell>
                    <TableCell align="right">
                      <Button
                        size="small"
                        color="error"
                        disabled={cancel.isPending || readOnly}
                        onClick={() => cancel.mutate(String(r.id))}
                      >
                        Cancel
                      </Button>
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        </TableContainer>
      )}
      </Box>
    </Panel>
  )
}
