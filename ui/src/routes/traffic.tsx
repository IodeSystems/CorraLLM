import { useState } from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { Box, Button, Chip, Tab, Tabs, Typography } from '@mui/material'
import { PageHeader } from '@/Panel'
import { ActivityLog } from '@/ActivityLog'
import { ActiveRequests } from '@/ActiveRequests'
import { ServiceProfiles } from '@/ServiceProfiles'
import { TrafficWarnings } from '@/TrafficWarnings'
import { TurnedAway } from '@/TurnedAway'
import { MoreCharts } from '@/routes/usage'
import { TimeWindowPicker, windowPhrase, type TimeWindow } from '@/TimeWindow'
import { C } from '@/theme'

/**
 * TRAFFIC — the requests themselves, over a span you choose (P56).
 *
 * In flight, completed, turned away, and why they waited. The numbers ABOUT
 * the requests — speed, cache, context, cost, split by caller and model — moved
 * to the dashboard on the main page in P56. "Traffic is a bit convoluted" was
 * this page answering two questions at once: what happened, and what it added
 * up to. It answers the first.
 *
 * Under it, collapsed, the queueing diagnostics — the per-caller service
 * distributions and the scheduler's own behaviour over time. They explain the
 * waits in the log, and they are the two heaviest queries here, so they are
 * not fetched until asked for.
 *
 * WINDOW IN THE URL, so it can be sent to somebody. "Look at nine this morning"
 * is a link, not an instruction to click four things.
 */
function Traffic() {
  const { key, from, to, minutes, tab: tabParam } = Route.useSearch()
  const tab: 'traffic' | 'queue' = tabParam === 'queue' ? 'queue' : 'traffic'
  const navigate = useNavigate()
  const [detail, setDetail] = useState(false)

  const window: TimeWindow =
    from && to ? { kind: 'absolute', fromMS: from, toMS: to } : { kind: 'relative', minutes: minutes ?? 60 }
  const setWindow = (w: TimeWindow) =>
    navigate({
      to: '/traffic',
      search: {
        ...(key ? { key } : {}),
        ...(tab === 'queue' ? { tab } : {}),
        ...(w.kind === 'absolute' ? { from: w.fromMS, to: w.toMS } : { minutes: w.minutes }),
      },
    })

  return (
    <Box sx={{ p: 3, display: 'flex', flexDirection: 'column', gap: 3 }}>
      <PageHeader title="Traffic">
        <TimeWindowPicker value={window} onChange={setWindow} />
      </PageHeader>

      {key && (
        <Box>
          <Chip
            size="small"
            label={`caller: ${key}`}
            onDelete={() => navigate({ to: '/traffic', search: tab === 'queue' ? { tab } : {} })}
          />
        </Box>
      )}

      {/* Replaces rather than pushes, like Settings: a tab is where you are. The
          live queue is its own tab so its rows coming and going never move the
          log under it. */}
      <Tabs
        value={tab}
        onChange={(_, v: 'traffic' | 'queue') =>
          navigate({
            to: '/traffic',
            search: {
              ...(key ? { key } : {}),
              ...(from && to ? { from, to } : minutes ? { minutes } : {}),
              ...(v === 'queue' ? { tab: v } : {}),
            },
            replace: true,
          })
        }
      >
        <Tab value="traffic" label="Traffic" />
        <Tab value="queue" label="Queue" />
      </Tabs>

      {tab === 'queue' && <ActiveRequests />}

      {tab === 'traffic' && (<>
      {/* ── Header ───────────────────────────────────────────────────────── */}

      {/* Anything wrong comes first, with the sentence and the button, not the
          table. Each line is lifted from the panel that measured it — the panels
          are still below for whoever wants the rows. */}
      <TrafficWarnings window={window} filterKey={key} />

      {/* ── Body ─────────────────────────────────────────────────────────── */}

      {/* The requests themselves, a page at a time. */}
      <ActivityLog
        title="Recent requests"
        window={window}
        filterKey={key}
        subtitle={
          key
            ? `${key}, ${windowPhrase(window)}; click a row for payloads`
            : `${windowPhrase(window)}, newest first; click a row for payloads`
        }
      />

      {/* The ones we sent away — traffic the completed-request log cannot show,
          because they never started. One panel, two readings: by caller, and
          promise by promise. */}
      <TurnedAway window={window} filterKey={key} />


      {/* ── Diagnostics, on request ──────────────────────────────────────── */}

      {/* A LABEL, not a panel. What it holds is panels, and a card inside a card
          is how a dense dashboard turns to mud (Panel.tsx). Same overline the
          chart groups already use. */}
      <Box>
        <Box sx={{ display: 'flex', alignItems: 'baseline', gap: 1.5, mb: 1, flexWrap: 'wrap' }}>
          <Typography variant="overline" sx={{ color: C.textMuted, textTransform: 'none', fontSize: 13, letterSpacing: 0 }}>
            Queueing detail
          </Typography>
          <Button size="small" onClick={() => setDetail((d) => !d)} sx={{ textTransform: 'none' }}>
            {detail ? 'hide' : 'show'}
          </Button>
          <Typography variant="caption" sx={{ color: C.textFaint }}>
            Why the waits above are what they are — per-caller service distributions, and the
            scheduler&apos;s own behaviour over time. The two heaviest queries on the page, so
            neither runs until you ask.
          </Typography>
        </Box>
        {/* Mounted only when open, which is also when either query is issued.
            Paying for both on every load was a real part of "this page takes
            forever to load". */}
        {detail && (
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: 3 }}>
            <ServiceProfiles window={window} />
            <MoreCharts window={window} />
          </Box>
        )}
      </Box>
      </>)}
    </Box>
  )
}

export const Route = createFileRoute('/traffic')({
  validateSearch: (
    s: Record<string, unknown>,
  ): { key?: string; from?: number; to?: number; minutes?: number; tab?: string } => {
    const num = (v: unknown) => {
      const n = Number(v)
      return Number.isFinite(n) && n > 0 ? n : undefined
    }
    return {
      key: typeof s.key === 'string' && s.key ? s.key : undefined,
      from: num(s.from),
      to: num(s.to),
      minutes: num(s.minutes),
      tab: s.tab === 'queue' ? 'queue' : undefined,
    }
  },
  component: Traffic,
})
