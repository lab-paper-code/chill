"use client"

import { useQueryClient } from "@tanstack/react-query"
import { useToast } from "@/components/kit"
import { useChillMutation } from "@/lib/client"
import type { OperationKind } from "@/lib/scheduler-actions"
import { failureToast, resultToast, touchesOperation } from "@/lib/scheduler-operations"

/** A manual operation body: its kind and the fields that kind takes. */
export type OperationBody = { kind: OperationKind; reason: string } & Record<string, unknown>
export type SchedulerOperation = { run: (body: OperationBody, close: () => void) => void; pending: boolean }

/**
 * One manual operation (POST v1/scheduler/operations). The server answers when the operation ends; the result
 * is a toast named by the body's kind. `close` runs on an answer and on a lost response, which is never retried.
 */
export function useSchedulerOperation(): SchedulerOperation {
  const mutation = useChillMutation()
  const client = useQueryClient()
  const { toast } = useToast()
  const run = (body: OperationBody, close: () => void) => mutation.mutate({ path: "v1/scheduler/operations", method: "POST", body }, {
    onSuccess: response => { toast(resultToast(response.data, body.kind)); close() },
    onError: error => { toast(failureToast(error)); if (error.unknownOutcome) close() },
    onSettled: () => client.invalidateQueries({ predicate: query => touchesOperation(query.queryKey) }),
  })
  return { run, pending: mutation.isPending }
}
