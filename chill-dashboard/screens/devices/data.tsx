"use client"

import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { TIME_PRESETS, TimeSeries, useNow, type Series, type TimeRangeValue } from "@/components/kit"
import { useChillQuery, useSession } from "@/lib/client"
import { ApiError, decodeResponse, relay, warmingDelay, warmingRetry } from "@/lib/client-transport"
import { chartRows, measurementHolds } from "@/lib/devices-view"
import { mergePowerSeries, parsePowerSeriesJSON, powerSeriesPath, type PowerPoint } from "@/lib/power-series"
import type { OperatingPower, OperatingPowerSeries, PoolsView, ProfilesView, RunsView, SchedulerSettings } from "@/lib/read-types"
import { deviceRows } from "@/lib/resources-data"
import { parseSchedulerJSON } from "@/lib/scheduler"
import { useLive } from "@/lib/use-live"
import { useCoverageInventory } from "@/hooks/use-measurement-data"

/** Last defined value, so a refetch under a new key does not blank the region. */
function useKept<T>(value: T | undefined): T | undefined {
  const [kept, setKept] = React.useState(value)
  if (value !== undefined && value !== kept) setKept(value)
  return value ?? kept
}

/**
 * Devices joined by UID from inventory, pools and the live stream; exclusion from scheduler settings;
 * for measuring devices, the request and run that hold them (live leases and one read of the running runs).
 */
export function useDevices() {
  const { state } = useLive()
  const { config } = useSession()
  const inventory = useCoverageInventory()
  const pools = useChillQuery<PoolsView>("v1/pools", { poll: true })
  const [etag, setEtag] = React.useState<string | null>(null)
  const settings = useChillQuery<SchedulerSettings>("v1/scheduler/settings", { decoder: parseSchedulerJSON, onResponse: response => setEtag(response.etag ?? null) })
  // Rows only seen in power metrics have no name to show or link to.
  const rows = React.useMemo(() => deviceRows(state, inventory.data, pools.data).filter(row => row.name), [state, inventory.data, pools.data])
  const excluded = React.useMemo(() => new Set(settings.data?.excludedNodes ?? []), [settings.data])
  const measuring = rows.filter(row => row.roles.includes("측정 중")).map(row => row.name)
  const runs = useChillQuery<RunsView>(`v1/namespaces/${encodeURIComponent(config.namespace)}/profiling-runs?${new URLSearchParams({ status: "running", limit: String(config.maxPageSize) })}`,
    { enabled: measuring.length > 0, poll: true })
  const measuringKey = measuring.join(",")
  const holds = React.useMemo(() => measurementHolds(measuringKey ? measuringKey.split(",") : [], state.snapshot?.reservations ?? [], runs.data?.runs ?? []),
    [measuringKey, state.snapshot?.reservations, runs.data])
  return { state, inventory, pools, settings, etag, rows, excluded, holds, runs }
}

/** Every profile measured on one device with the preparations (the full form; view=summary drops them), read page by page. */
export function useNodeProfiles(node: string, enabled: boolean) {
  const { token } = useSession()
  const path = `v1/scheduler/profiles?${new URLSearchParams({ node })}`
  return useQuery<ProfilesView, ApiError>({ queryKey: ["chill", path, "pages"], enabled: !!token && enabled, retry: warmingRetry, retryDelay: warmingDelay, queryFn: async ({ signal }) => {
    const profiles: NonNullable<ProfilesView["profiles"]> = []
    for (let offset = 0; ;) {
      const response = await relay(`${path}&${new URLSearchParams({ limit: "50", offset: String(offset) })}`, token, signal)
      const page = decodeResponse(response.body, parseSchedulerJSON) as ProfilesView
      profiles.push(...page.profiles ?? [])
      if (page.page?.nextOffset === undefined) return { ...page, profiles }
      if (page.page.nextOffset <= offset) throw new ApiError(0, "프로파일 페이지가 전진하지 않습니다", null)
      offset = page.page.nextOffset
    }
  } })
}

const LIVE_REACH_MS = 60_000
// The server retains power samples a moment after they are taken; a window ending at "now" reads as incomplete.
const RETAINED_MS = 5_000

/**
 * Power over a range: server buckets merged with the live per-second watts.
 * A recent range re-reads the server every minute so the history always meets the 10-minute live buffer;
 * its server reads end a few seconds back so the window is fully retained.
 * `window` is the server's own total for the same range (energy, mean power, gaps).
 */
export function usePower(range: TimeRangeValue) {
  const { state } = useLive()
  const now = useNow()
  const [anchor, setAnchor] = React.useState(0)
  const recent = "preset" in range
  if (recent && now && now - anchor >= LIVE_REACH_MS) setAnchor(now)
  const span = recent ? TIME_PRESETS[range.preset].ms : range.to - range.from
  const end = recent ? anchor && anchor - RETAINED_MS : range.to
  const from = new Date(end - span).toISOString(), to = new Date(end).toISOString()
  const seriesPath = end ? powerSeriesPath(from, to, span <= 900_000 ? "5s" : "30s") : null
  const series = useChillQuery<OperatingPowerSeries>(seriesPath ?? "v1/observations/power", { enabled: !!seriesPath, decoder: parsePowerSeriesJSON })
  const window = useChillQuery<OperatingPower>(`v1/observations/power?${new URLSearchParams({ from, to })}`, { enabled: !!end, decoder: parseSchedulerJSON })
  const seed = useKept(series.data)
  const total = useKept(window.data)
  // A recent range follows the clock; a chosen range stays put.
  const shownEnd = recent ? now : range.to
  const points = React.useMemo(() => shownEnd ? mergePowerSeries(seed, state.metrics, shownEnd, span) : [], [seed, state.metrics, shownEnd, span])
  return { points, domain: [shownEnd - span, shownEnd] as [number, number], series: { ...series, data: seed, isPending: !seed && series.isPending }, window: { ...window, data: total } }
}

export function PowerChart({ points, domain, series, values, label, height }: {
  points: PowerPoint[]; domain: [number, number]; series: Series[]
  values: (point: PowerPoint) => Record<string, number | null>; label: string; height?: number
}) {
  const data = React.useMemo(() => chartRows(points, values), [points, values])
  return <TimeSeries data={data} series={series} unit="W" domain={domain} label={label} height={height} legend={series.length > 1} />
}
