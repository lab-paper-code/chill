"use client"

import * as React from "react"
import { Button, DataTable, Dialog, Fields, ReasonField, type Column } from "@/components/kit"
import { InputBlock } from "@/components/custom/blocks/InputBlock"
import { Label } from "@/components/ui/label"
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group"
import { formatNumber } from "@/lib/format"
import { routingShare } from "@/lib/live-display"
import { useSchedulerOperation, type SchedulerOperation } from "@/lib/use-scheduler-operation"

/** One serving instance of the service: device label and its current live weight. */
export type RoutingTarget = { id: string; device: string; weight: number | undefined }
type Mode = "route" | "unroute" | "release"
const modeLabels: Record<Mode, string> = { route: "가중치 지정", unroute: "새 요청 차단", release: "기본 분배" }
const MAX_WEIGHT = 2147483647

/** The stored routing declaration in the dialog's words: weights, blocked, or none (the scheduler routes). */
export const routingLabel = (declared: Record<string, number> | undefined): string =>
  modeLabels[!declared ? "release" : Object.keys(declared).length ? "route" : "unroute"]

/** Per-instance weights, block new requests, or return to the scheduler's routing; POST v1/scheduler/operations. */
type RoutingDialogProps = {
  open: boolean; onOpenChange: (open: boolean) => void
  name: string; uid: string
  targets: RoutingTarget[]
  /** The stored routing declaration for this service, when one exists. */
  declared: Record<string, number> | undefined
}
export function RoutingDialog(props: RoutingDialogProps) {
  const operation = useSchedulerOperation()
  // A fresh form each time the dialog opens, so the draft starts from the current routing.
  const [opened, setOpened] = React.useState(0)
  const [wasOpen, setWasOpen] = React.useState(props.open)
  if (props.open !== wasOpen) {
    setWasOpen(props.open)
    if (props.open) setOpened(count => count + 1)
  }
  return <RoutingForm key={opened} {...props} operation={operation} />
}

function RoutingForm({ open, onOpenChange, name, uid, targets, declared, operation }: RoutingDialogProps & { operation: SchedulerOperation }) {
  const [mode, setMode] = React.useState<Mode>(targets.length ? "route" : declared ? "release" : "unroute")
  const [draft, setDraft] = React.useState<Record<string, string>>(() => Object.fromEntries(targets.map(target => [target.id, String(declared?.[target.id] ?? target.weight ?? 0)])))
  const [reason, setReason] = React.useState("")
  const current = Object.fromEntries(targets.flatMap(target => target.weight == null ? [] : [[target.id, target.weight]]))
  const weights = Object.fromEntries(targets.map(target => [target.id, Number(draft[target.id])]).filter(([, weight]) => Number(weight) > 0)) as Record<string, number>
  const weightsValid = targets.every(target => /^\d+$/.test(draft[target.id] ?? "") && Number(draft[target.id]) <= MAX_WEIGHT) && Object.keys(weights).length > 0
  const ready = (mode !== "route" || weightsValid) && reason.trim() !== ""

  const after = (target: RoutingTarget): React.ReactNode =>
    mode === "release" ? null : mode === "unroute" ? "0" : weightsValid ? formatNumber(routingShare(weights, target.id) ?? 0, 1) : null
  const columns: Column<RoutingTarget>[] = [
    { key: "device", header: "장치", cell: target => target.device },
    { key: "before", header: "현재", unit: "%", numeric: true, cell: target => current[target.id] == null ? null : formatNumber(routingShare(current, target.id), 1), missingReason: "분배 없음" },
    ...(mode === "route" ? [{
      key: "weight", header: "가중치", numeric: true, width: "8rem",
      cell: (target: RoutingTarget) => (
        <InputBlock
          type="number" inputSize="sm" aria-label={`${target.device} 가중치`} required min={0} max={MAX_WEIGHT} step={1}
          value={draft[target.id] ?? ""} onChange={event => setDraft(values => ({ ...values, [target.id]: event.target.value }))}
          disabled={operation.pending}
        />
      ),
    }] : []),
    { key: "after", header: "변경 후", unit: "%", numeric: true, cell: after, missingReason: mode === "release" ? "스케줄러가 정함" : "가중치 확인 필요" },
  ]

  const submit = () => {
    if (!ready || operation.pending) return
    operation.run({ kind: mode, workloadUID: uid, ...(mode === "route" ? { weights } : {}), reason: reason.trim() }, () => onOpenChange(false))
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange} title="분배 수정" size="lg" busy={operation.pending} onSubmit={submit} footer={<>
      <Button type="button" variant="outline" disabled={operation.pending} onClick={() => onOpenChange(false)}>취소</Button>
      <Button type="submit" variant="default" disabled={!ready} loading={operation.pending}>적용</Button>
    </>}>
        <RadioGroup value={mode} onValueChange={value => setMode(value as Mode)} className="flex flex-wrap gap-x-5 gap-y-2" aria-label="분배 방식" disabled={operation.pending}>
          <Label><RadioGroupItem value="route" disabled={!targets.length} />{modeLabels.route}</Label>
          <Label><RadioGroupItem value="unroute" />{modeLabels.unroute}</Label>
          <Label><RadioGroupItem value="release" disabled={!declared} />{modeLabels.release}</Label>
        </RadioGroup>
        <Fields columns={3} items={[
          { label: "대상", value: name },
          { label: "현재", value: routingLabel(declared) },
          { label: "변경 후", value: modeLabels[mode] },
        ]} />
        {targets.length > 0 && <DataTable label="분배 변경 전후" rows={targets} rowKey={target => target.id} columns={columns} pageSize={0} />}
        <ReasonField value={reason} onChange={setReason} required disabled={operation.pending} />
    </Dialog>
  )
}
