"use client"

import * as React from "react"
import Link from "next/link"
import { Button, ConfirmDialog, Dialog, EmptyState, Fields, QueryBoundary, ReasonField, Select, buttonClassName, type BoundaryQuery } from "@/components/kit"
import { useChillQuery } from "@/lib/client"
import { powerModeLabel } from "@/lib/display-labels"
import type { WorkloadSummary } from "@/lib/domain"
import type { NodeRef, SchedulerSettings, WorkloadRef } from "@/lib/read-types"
import { operationLabel } from "@/lib/scheduler-actions"
import { powerBody, prepareBlock, prepareBody, preparableProfiles, removeBody, serviceMissing } from "@/lib/scheduler-operations"
import { useSchedulerOperation } from "@/lib/use-scheduler-operation"
import { useNodeProfiles } from "./data"

/** Counts openings, so a form keyed by it starts empty each time its dialog opens. */
function useOpenCount(open: boolean): number {
  const [count, setCount] = React.useState(0)
  const [wasOpen, setWasOpen] = React.useState(open)
  if (open !== wasOpen) {
    setWasOpen(open)
    if (open) setCount(value => value + 1)
  }
  return count
}

type PowerProps = { open: boolean; onOpenChange: (open: boolean) => void; device: NodeRef; current: string; modes: string[] }
/** Power mode change: one of the device class's other actuated modes; the server refuses a device that holds an instance. */
export function PowerDialog(props: PowerProps) {
  return <PowerForm key={useOpenCount(props.open)} {...props} />
}
function PowerForm({ open, onOpenChange, device, current, modes }: PowerProps) {
  const operation = useSchedulerOperation()
  const [mode, setMode] = React.useState("")
  const [reason, setReason] = React.useState("")
  const ready = !!mode && reason.trim() !== ""
  const submit = () => {
    if (ready && !operation.pending) operation.run(powerBody(device, mode, reason), () => onOpenChange(false))
  }
  return (
    <Dialog open={open} onOpenChange={onOpenChange} title={operationLabel("power")} busy={operation.pending} onSubmit={submit} footer={<>
      <Button type="button" variant="outline" disabled={operation.pending} onClick={() => onOpenChange(false)}>취소</Button>
      <Button type="submit" variant="default" disabled={!ready} disabledReason="입력 필요" loading={operation.pending}>변경</Button>
    </>}>
      <Select label="전력 모드" required options={modes.map(value => ({ value, label: powerModeLabel(value) }))} value={mode} onChange={setMode} disabled={operation.pending} />
      <Fields columns={3} items={[
        { label: "대상", value: device.name },
        { label: "현재", value: current ? powerModeLabel(current) : null, reason: "전력 모드 미확인" },
        { label: "변경 후", value: mode ? powerModeLabel(mode) : null, reason: "선택 필요" },
      ]} />
      <ReasonField value={reason} onChange={setReason} required disabled={operation.pending} />
    </Dialog>
  )
}

type PrepareProps = {
  open: boolean; onOpenChange: (open: boolean) => void; device: NodeRef; powerMode: string
  /** Profile IDs that already have an instance on the device. */ used: ReadonlySet<string>
  settings: BoundaryQuery<SchedulerSettings>
}
/** 인스턴스 준비: a service outside autonomous control, a profile measured here for its model, and a measured batch cap. */
export function PrepareDialog(props: PrepareProps) {
  return <PrepareForm key={useOpenCount(props.open)} {...props} />
}
function PrepareForm({ open, onOpenChange, device, powerMode, used, settings }: PrepareProps) {
  const operation = useSchedulerOperation()
  const workloads = useChillQuery<WorkloadSummary[]>("v1/workloads?view=summary", { enabled: open })
  const profiles = useNodeProfiles(device.name, open)
  const [uid, setUID] = React.useState("")
  const [profileID, setProfileID] = React.useState("")
  const [batch, setBatch] = React.useState("")
  const [reason, setReason] = React.useState("")

  const autonomous = settings.data?.autonomousWorkloads ?? []
  const services = (workloads.data ?? []).filter(item => !autonomous.includes(item.desired.metadata.uid))
    .sort((a, b) => a.desired.metadata.name.localeCompare(b.desired.metadata.name))
  const service = services.find(item => item.desired.metadata.uid === uid)
  const model = service ? service.appliedDefinition?.model.name ?? service.desired.spec.modelRef.name : ""
  const choices = service ? preparableProfiles(profiles.data, device, model, used) : []
  const profile = choices.find(item => item.id === profileID)
  const maxBatch = profile ? Number(batch || profile.batches.at(-1)) : 0
  const block = prepareBlock(powerMode, profile)
  const ready = !!service && !!profile && !block && reason.trim() !== ""
  const query: BoundaryQuery<WorkloadSummary[]> = {
    data: workloads.data && settings.data ? services : undefined, error: workloads.error ?? settings.error,
    isPending: workloads.isPending || settings.isPending, refetch: () => { void workloads.refetch(); void settings.refetch() },
  }
  const submit = () => {
    if (ready && profile && !operation.pending) operation.run(prepareBody(uid, profile, device, maxBatch, reason), () => onOpenChange(false))
  }
  const profilePlaceholder = !service ? "서비스 선택 필요" : profiles.isPending ? "조회 중" : choices.length ? "선택" : "준비할 프로파일 없음"
  return (
    <Dialog open={open} onOpenChange={onOpenChange} title={operationLabel("prepare")} busy={operation.pending} onSubmit={submit} footer={<>
      <Button type="button" variant="outline" disabled={operation.pending} onClick={() => onOpenChange(false)}>취소</Button>
      <Button type="submit" variant="default" disabled={!ready} disabledReason={block ?? (!query.data ? "조회 중" : services.length ? "입력 필요" : "서비스 없음")} loading={operation.pending}>준비</Button>
    </>}>
      {/* The fields sit in the dialog's form grid; the boundary covers reading, failure and no service. */}
      {query.data?.length ? <>
        <Select
          label="서비스" required options={query.data.map(item => ({ value: item.desired.metadata.uid, label: item.desired.metadata.name }))} value={uid}
          onChange={next => { setUID(next); setProfileID(""); setBatch("") }} disabled={operation.pending}
        />
        <Select
          label="프로파일" required options={choices.map(item => ({ value: item.id, label: item.label, group: item.group }))} value={profileID}
          onChange={next => { setProfileID(next); setBatch("") }} placeholder={profilePlaceholder} error={service && profiles.error ? "조회 실패" : undefined}
          disabled={operation.pending || !choices.length}
        />
        <Select
          label="배치 상한" required options={(profile?.batches ?? []).map(value => ({ value: String(value), label: String(value) }))}
          value={profile ? String(maxBatch) : ""} onChange={setBatch} placeholder="프로파일 선택 필요" disabled={operation.pending || !profile}
        />
        <Fields columns={2} items={[
          { label: "장치 전력 모드", value: powerMode ? powerModeLabel(powerMode) : null, reason: "전력 모드 미확인" },
          { label: "프로파일 전력 모드", value: profile ? powerModeLabel(profile.powerMode) : null, reason: "프로파일 선택 필요" },
        ]} />
        <ReasonField value={reason} onChange={setReason} required disabled={operation.pending} />
      </> : (
        <QueryBoundary
          query={query} skeleton="block" isEmpty={() => true}
          empty={<EmptyState compact title="자동 제어 꺼진 서비스 없음" action={<Link href="/services" className={buttonClassName({ variant: "outline", size: "sm" })}>서비스 목록</Link>} />}
        >
          {() => null}
        </QueryBoundary>
      )}
    </Dialog>
  )
}

/** Removal of one instance for one service; refused by the server while the instance is routed or owns requests. */
export function RemoveDialog({ open, onOpenChange, device, target }: {
  open: boolean; onOpenChange: (open: boolean) => void; device: NodeRef
  target: { instance: string; service: WorkloadRef } | null
}) {
  const operation = useSchedulerOperation()
  return (
    <ConfirmDialog
      open={open} onOpenChange={onOpenChange} title={operationLabel("remove")} target={device.name} tone="destructive" confirmLabel="제거" reason={{ required: true }} pending={operation.pending}
      onConfirm={reason => { if (target) operation.run(removeBody(target.service.uid, device, target.instance, reason), () => onOpenChange(false)) }}
    >
      <Fields columns={1} items={[{ label: "서비스", value: target?.service.name ?? null, reason: serviceMissing }]} />
    </ConfirmDialog>
  )
}
