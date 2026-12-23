import { appendFileSync } from "node:fs"

type TxEvent = {
  label: string
  txHash: string
  nonce?: number
  polls: number
  elapsedMs: number
  block?: number
  status?: number | null
  gasUsed?: string
  outcome: "confirmed" | "reverted" | "timeout" | "rpc_error"
}

// Keep the schema narrow. Never serialize signers, RPC payloads or raw errors.
export function traceTx(event: TxEvent) {
  const file = process.env.NIBIRU_E2E_TRACE
  if (!file) return
  const record = {
    time: new Date().toISOString(),
    runId: process.env.GITHUB_RUN_ID ?? process.pid,
    attempt: process.env.GITHUB_RUN_ATTEMPT,
    event: "tx.wait",
    ...event,
  }
  appendFileSync(file, JSON.stringify(record) + "\n")
}
