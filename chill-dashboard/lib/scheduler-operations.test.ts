import assert from "node:assert/strict"
import test from "node:test"
import type { InventoryClass, ProfilesView } from "./read-types.ts"
import { failureToast, powerBlock, powerBody, prepareBlock, prepareBody, preparableProfiles, removeBlock, removeBody, resetBody, resultToast, selectableModes, touchesOperation } from "./scheduler-operations.ts"

const device = { name: "genesis2", uid: "node-uid" }
const profile = (id: string, fields: { node?: string; model?: string; mode?: string; batches?: number[] } = {}) => ({
  id, nodeName: fields.node ?? "genesis2",
  condition: { logicalModel: fields.model ?? "resnet", powerMode: fields.mode ?? "MAXN", artifact: { executionPath: "firstfloor-ort-cuda-amd64" } },
  batches: (fields.batches ?? [4, 1, 16]).map(batch => ({ batch })),
})
const prepared = (id: string, uid = "node-uid") => [id, { name: `pod-${id}`, instance: { id: `pod-${id}`, node: { name: "genesis2", uid }, maxBatch: 16 }, memoryBytes: 1 }]
const view = (profiles: ReturnType<typeof profile>[], preparations: unknown[][]) => ({ configVersion: "1", profiles, insufficiencies: null, preparations: Object.fromEntries(preparations) }) as unknown as ProfilesView

test("preparable profiles: this device, the service's model, a preparation for this node, no instance of it yet", () => {
  const catalog = view([
    profile("ok"), profile("other-model", { model: "bert" }), profile("other-node", { node: "jetsono" }),
    profile("no-preparation"), profile("replaced-node"), profile("used"), profile("low", { mode: "15W", batches: [2, 1] }),
  ], [prepared("ok"), prepared("other-model"), prepared("other-node"), prepared("replaced-node", "old-uid"), prepared("used"), prepared("low")])
  const offered = preparableProfiles(catalog, device, "resnet", new Set(["used"]))
  assert.deepEqual(offered.map(row => row.id), ["low", "ok"])
  assert.deepEqual(offered.map(row => [row.group, row.batches]), [["15W", [1, 2]], ["MAXN", [1, 4, 16]]])
  assert.equal(offered[1].label, "CUDA x86 64비트 MAXN")
  assert.deepEqual(preparableProfiles({ ...catalog, preparations: undefined }, device, "resnet", new Set()), [])
})

test("prepare is blocked when the device runs another power mode than the profile", () => {
  assert.equal(prepareBlock("15W", { powerMode: "MAXN" }), "전력 모드 다름")
  assert.equal(prepareBlock("MAXN", { powerMode: "MAXN" }), undefined)
  assert.equal(prepareBlock("MAXN", undefined), undefined)
})

test("selectable power modes leave out Fixed and the current mode", () => {
  const cls = { powerModes: [
    { name: "MAXN", actuator: { kind: "JetsonNVPModel", jetsonNVPModel: { id: 0 } } },
    { name: "15W", actuator: { kind: "JetsonNVPModel", jetsonNVPModel: { id: 1 } } },
    { name: "fixed", actuator: { kind: "Fixed" } },
  ] } as InventoryClass
  assert.deepEqual(selectableModes(cls, "MAXN"), ["15W"])
  assert.deepEqual(selectableModes(undefined, "MAXN"), [])
  assert.equal(powerBlock(1, ["15W"]), "인스턴스 있음")
  assert.equal(powerBlock(0, []), "바꿀 모드 없음")
  assert.equal(powerBlock(0, ["15W"]), undefined)
})

test("removal is blocked while routed, while accepted requests remain, and under autonomous control", () => {
  const routing = { a: { i1: 0, i2: 3 }, b: { i3: 1 } }
  assert.equal(removeBlock(routing, "i3", "a", [], 0), "분배 중")
  assert.equal(removeBlock({}, "i1", "a", [], 2), "이전 요청 남음")
  assert.equal(removeBlock(routing, "i1", "a", ["a"], 0), "자동 제어 중")
  assert.equal(removeBlock(routing, "i1", "a", undefined, 0), "스케줄러 설정 조회 중")
  assert.equal(removeBlock(routing, "i1", undefined, [], 0), "서비스 미확인")
  assert.equal(removeBlock(routing, "i1", "a", ["b"], 0), undefined)
})

test("bodies carry exactly the fields the server allows for their kind", () => {
  const node = { ...device, extra: true }
  assert.deepEqual(powerBody(node, "15W", " slow "), { kind: "power", node: device, powerMode: "15W", reason: "slow" })
  const choice = { id: "p", batches: [1, 4, 16] }
  assert.deepEqual(prepareBody("w", choice, node, 16, "r"), { kind: "prepare", workloadUID: "w", profileID: "p", node: device, reason: "r" })
  assert.deepEqual(prepareBody("w", choice, node, 4, "r"), { kind: "prepare", workloadUID: "w", profileID: "p", node: device, maxBatch: 4, reason: "r" })
  assert.deepEqual(removeBody("w", node, "inst", "r"), { kind: "remove", workloadUID: "w", node: device, instance: "inst", reason: "r" })
  assert.deepEqual(resetBody("w", "r"), { kind: "reset", workloadUIDs: ["w"], reason: "r" })
})

test("toasts: named by the history word of the kind; a result not complete or with an error fails; a lost response is 결과 미확인", () => {
  assert.deepEqual(resultToast({ status: "complete" }, "remove"), { title: "인스턴스 제거 완료", type: "success" })
  assert.deepEqual(resultToast({ status: "partial" }, "prepare"), { title: "실행 준비 실패", description: "일부 완료", type: "error" })
  assert.equal(resultToast({ status: "complete" }, "power").title, "전력 모드 변경 완료")
  assert.equal(resultToast({ status: "complete", error: "x" }, "reset").type, "error")
  assert.equal(failureToast({ status: 0, data: null, unknownOutcome: true }).title, "결과 미확인")
  assert.deepEqual(failureToast({ status: 409, data: { code: "OperationConflict" }, unknownOutcome: false }), { title: "다른 변경과 충돌", description: "진행 중인 변경 있음", type: "error" })
  assert.equal(failureToast({ status: 400, data: { code: "Mystery" }, unknownOutcome: false }).description, "HTTP 400")
})

test("an operation invalidates scheduler reads and pools only", () => {
  assert.ok(touchesOperation(["chill", "v1/scheduler/settings"]))
  assert.ok(touchesOperation(["chill", "v1/scheduler/profiles?node=a", "pages"]))
  assert.ok(touchesOperation(["chill", "v1/pools"]))
  assert.ok(!touchesOperation(["chill", "v1/workloads?view=summary"]))
  assert.ok(!touchesOperation(["chill", "v1/poolsx"]))
})
