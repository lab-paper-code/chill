// Manual scheduler operations (POST v1/scheduler/operations): request bodies with exactly the fields
// servingstate.DecodeManualOperation allows per kind, the choices the dialogs offer, and the result toasts.
import type { ApiError } from "./client-transport.ts"
import { executionPathLabel, powerModeLabel } from "./display-labels.ts"
import type { InventoryClass, NodeRef, ProfilesView } from "./read-types.ts"
import { operationLabel, type OperationKind } from "./scheduler-actions.ts"
import { actionStatus, codeMessage, errorCodeLabel } from "./status-labels.ts"

export type OperationToast = { title: string; description?: string; type: "success" | "warning" | "error" }

/** Toast for a failed mutation. A lost response is "결과 미확인", never retried. */
export function failureToast(error: Pick<ApiError, "status" | "data" | "unknownOutcome">): OperationToast {
  if (error.unknownOutcome || error.status === 0) return { title: "결과 미확인", type: "warning" }
  const code = (error.data as { code?: unknown } | null)?.code
  // A known code reads as its label; an unknown one stays out of the layout (원본 is in the response).
  const description = typeof code === "string" ? codeMessage(code) : undefined
  if (error.status === 409) return { title: "다른 변경과 충돌", description: description ?? "최신 상태를 다시 읽음", type: "error" }
  if (error.status === 401 || error.status === 403) return { title: "권한 없음", description, type: "error" }
  return { title: "실패", description: description ?? `HTTP ${error.status}`, type: "error" }
}

/** Toast for an answered operation, named by its kind: an OperationResult that is not complete, or carries an error, failed. */
export function resultToast(data: unknown, kind: OperationKind): OperationToast {
  const result = data as { status?: unknown; error?: unknown } | null, label = operationLabel(kind)
  if (typeof result?.status !== "string") return { title: `${label} 요청 접수됨`, type: "success" }
  if (result.status !== "complete" || result.error) return { title: `${label} 실패`, description: actionStatus(result.status).label, type: "error" }
  return { title: `${label} 완료`, type: "success" }
}

/** Reads an operation can change: every scheduler read (settings, state, profiles, history) and the pools. */
export const touchesOperation = (key: readonly unknown[]): boolean => typeof key[1] === "string" && /^v1\/(scheduler|pools)(?:[/?]|$)/.test(key[1])

const node = (ref: NodeRef): NodeRef => ({ name: ref.name, uid: ref.uid })
export const powerBody = (device: NodeRef, powerMode: string, reason: string) => ({ kind: "power" as const, node: node(device), powerMode, reason: reason.trim() })
/** `maxBatch` only when it differs from the largest measured batch, the preparation's own cap. */
export const prepareBody = (workloadUID: string, profile: Pick<PreparableProfile, "id" | "batches">, device: NodeRef, maxBatch: number, reason: string) => ({
  kind: "prepare" as const, workloadUID, profileID: profile.id, node: node(device), ...(maxBatch !== profile.batches.at(-1) ? { maxBatch } : {}), reason: reason.trim(),
})
export const removeBody = (workloadUID: string, device: NodeRef, instance: string, reason: string) => ({ kind: "remove" as const, workloadUID, node: node(device), instance, reason: reason.trim() })
export const resetBody = (workloadUID: string, reason: string) => ({ kind: "reset" as const, workloadUIDs: [workloadUID], reason: reason.trim() })

/** Modes a power operation may request: the device class's actuated modes other than the current one. */
export const selectableModes = (cls: InventoryClass | undefined, current: string): string[] =>
  (cls?.powerModes ?? []).filter(mode => mode.actuator.kind !== "Fixed" && mode.name !== current).map(mode => mode.name)

/** Why "전력 모드 변경" is unavailable; the server refuses a Node that holds an instance. */
export const powerBlock = (instances: number, modes: string[]): string | undefined =>
  instances > 0 ? "인스턴스 있음" : modes.length === 0 ? "바꿀 모드 없음" : undefined

export type PreparableProfile = { id: string; label: string; group: string; powerMode: string; batches: number[] }

/**
 * Profiles a prepare may name on this device for a service's model: measured on the device, with a preparation
 * for it, and without an instance of that profile already there (one instance per profile).
 */
export function preparableProfiles(view: ProfilesView | undefined, device: NodeRef, model: string, used: ReadonlySet<string>): PreparableProfile[] {
  return (view?.profiles ?? []).flatMap(profile => {
    const preparation = view?.preparations?.[profile.id], mode = profile.condition.powerMode
    if (profile.nodeName !== device.name || profile.condition.logicalModel !== model || preparation?.instance.node.uid !== device.uid || used.has(profile.id)) return []
    const batches = (profile.batches ?? []).map(row => row.batch).sort((a, b) => a - b)
    if (!batches.length) return []
    return [{ id: profile.id, label: `${executionPathLabel(profile.condition.artifact.executionPath)} ${powerModeLabel(mode)}`, group: powerModeLabel(mode), powerMode: mode, batches }]
  }).sort((a, b) => a.group.localeCompare(b.group) || a.label.localeCompare(b.label) || a.id.localeCompare(b.id))
}

/** A prepare runs only in the power mode its profile was measured in. */
export const prepareBlock = (deviceMode: string, profile: Pick<PreparableProfile, "powerMode"> | undefined): string | undefined =>
  profile && profile.powerMode !== deviceMode ? "전력 모드 다름" : undefined

/** The reason a row or field has no service to name. */
export const serviceMissing = "서비스 미확인"

/**
 * Why "인스턴스 제거" is unavailable: the server refuses an instance any service still routes to, one that still owns
 * accepted requests (`inFlight`, running plus waiting), and a service under autonomous control.
 * `autonomous` is undefined until the scheduler settings are read.
 */
export function removeBlock(routing: Record<string, Record<string, number>> | undefined, instance: string, serviceUID: string | undefined, autonomous: readonly string[] | undefined, inFlight: number): string | undefined {
  if (!serviceUID) return serviceMissing
  if (Object.values(routing ?? {}).some(weights => (weights[instance] ?? 0) > 0)) return "분배 중"
  // The status vocabulary's word for requests an instance still owns: "이전 요청 남음".
  if (inFlight > 0) return errorCodeLabel("DrainIncomplete")
  if (!autonomous) return "스케줄러 설정 조회 중"
  return autonomous.includes(serviceUID) ? "자동 제어 중" : undefined
}
