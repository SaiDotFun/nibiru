#!/usr/bin/env bun
import { pollUntil } from "./testdeps"

type TxEvent = {
  type: string
  attributes: { key: string; value: string }[]
}

export type TxResRaw = {
  height: string
  txhash: string
  codespace: string
  code: number
  raw_log: string
  events: TxEvent[]
  gas_wanted: string
  gas_used: string
}

const CONFIG = {
  node: process.env.COMET_RPC_ENDPOINT ?? "http://localhost:26657",
  chainId: "nibiru-localnet-0",
  fees: "750000unibi",
  gas: "30000000",
  keyringBackend: "test",
  sudoFromKey: "validator",
}

// NIBIRU_LOCALNET_HOME is the variable x/cli/localnet.sh reads.
const HOME_FLAG = process.env.NIBIRU_LOCALNET_HOME
  ? ` --home ${process.env.NIBIRU_LOCALNET_HOME}`
  : ""
const CLI_FLAGS = `--node ${CONFIG.node}${HOME_FLAG}`
const TX_FLAGS = `--fees ${CONFIG.fees} --gas ${CONFIG.gas} --yes --keyring-backend ${CONFIG.keyringBackend} --chain-id ${CONFIG.chainId} ${CLI_FLAGS}`

export async function execCommand(
  command: string,
): Promise<{ stdout: string; stderr: string }> {
  const proc = Bun.spawn(["bash", "-c", command], {
    env: process.env as Record<string, string>,
    stdout: "pipe",
    stderr: "pipe",
  })

  const stdout = await new Response(proc.stdout).text()
  const stderr = await new Response(proc.stderr).text()

  const exitCode = await proc.exited
  if (exitCode !== 0) {
    throw new Error(
      `Command exited with code ${exitCode}: ${stderr || stdout || command}`,
    )
  }

  return { stdout, stderr }
}

export async function waitForTx(txhash: string): Promise<TxResRaw> {
  const query = `nibid q tx ${txhash} ${CLI_FLAGS}`
  const stdout = await pollUntil(
    query,
    () =>
      execCommand(query).then(
        ({ stdout }) => stdout,
        (error) => {
          // The tx index lags the broadcast until the next block commits.
          if (/not found/i.test(String(error))) return null
          throw error
        },
      ),
    (stdout) => stdout !== null,
  )
  return JSON.parse(stdout!) as TxResRaw
}

export function ensureTxOk(result: TxResRaw): void {
  const rawLog = result.raw_log || ""

  if (rawLog.includes("failed to execute message")) {
    throw new Error(`Transaction failed: ${rawLog}`)
  }

  if (result.code !== 0) {
    throw new Error(
      `Transaction failed with code ${result.code}: ${rawLog || result.txhash}`,
    )
  }
}

export async function addZeroGasContract(evmAddr: string): Promise<void> {
  const actors = JSON.stringify({
    senders: [] as string[],
    contracts: [] as string[],
    always_zero_gas_contracts: [evmAddr],
  })

  const cmd = `nibid tx sudo edit-zero-gas '${actors}' --from ${CONFIG.sudoFromKey} ${TX_FLAGS}`

  const { stdout } = await execCommand(cmd)
  const txhash = JSON.parse(stdout).txhash as string

  const txRes = await waitForTx(txhash)
  ensureTxOk(txRes)
}
