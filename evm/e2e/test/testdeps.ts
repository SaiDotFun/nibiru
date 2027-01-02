import { config } from "dotenv"
import { ethers, Wallet } from "ethers"

import { localnetOptions } from "../passkey-sdk/src/localnet-options"
import { NonceRetryingSigner } from "../passkey-sdk/src/nonce-retry"

config()

const JSON_RPC_ENDPOINT =
  process.env.JSON_RPC_ENDPOINT ?? "http://127.0.0.1:8545"
/** Maximum time to wait for EVM JSON-RPC readiness before failing tests. */
const RPC_READY_TIMEOUT_MS = 24000
/** How often to print progress while waiting for EVM JSON-RPC readiness. */
const RPC_READY_PULSE_MS = 3000
/** How frequently to probe `eth_blockNumber` while waiting for readiness. */
const RPC_READY_RETRY_MS = 250

/**
 * Poll `eth_blockNumber` until EVM JSON-RPC is ready, or throw after timeout.
 *
 * Localnet brings up multiple RPC surfaces with different startup times.
 * In CI benchmarking, the EVM JSON-RPC endpoint (:8545) is typically the last
 * to become available (~20s), so tests gate on this endpoint to avoid
 * intermittent "connection refused" races during early startup.
 */
const waitForEvmJsonRpcReady = async () => {
  const startedAt = Date.now()
  let lastPulseAt = 0
  let attempts = 0
  let lastError = "unknown error"

  while (Date.now() - startedAt < RPC_READY_TIMEOUT_MS) {
    attempts++
    try {
      const response = await fetch(JSON_RPC_ENDPOINT, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          jsonrpc: "2.0",
          method: "eth_blockNumber",
          params: [],
          id: 1,
        }),
      })

      if (!response.ok) {
        lastError = `http ${response.status}`
      } else {
        const payload = (await response.json()) as {
          result?: string
          error?: unknown
        }
        if (payload.result && BigInt(payload.result) > 0n) {
          return
        }
        lastError = payload.error
          ? JSON.stringify(payload.error)
          : `no block yet (result: ${payload.result})`
      }
    } catch (err) {
      lastError = err instanceof Error ? err.message : String(err)
    }

    const now = Date.now()
    if (now - lastPulseAt >= RPC_READY_PULSE_MS) {
      const elapsed = now - startedAt
      console.log(
        `[evm/e2e setup] waiting for EVM JSON-RPC (${elapsed}ms/${RPC_READY_TIMEOUT_MS}ms) at ${JSON_RPC_ENDPOINT}; last error: ${lastError}`,
      )
      lastPulseAt = now
    }

    await new Promise((resolve) => setTimeout(resolve, RPC_READY_RETRY_MS))
  }

  throw new Error(
    `[evm/e2e setup] timed out after ${RPC_READY_TIMEOUT_MS}ms waiting for EVM JSON-RPC at ${JSON_RPC_ENDPOINT} (attempts=${attempts}, last error=${lastError})`,
  )
}

let preflightPromise: Promise<void> | null = null
let preflightError: unknown = null

/**
 * Run one-time test preflight for EVM RPC readiness.
 *
 * - First caller starts the check.
 * - Concurrent callers await the same in-flight promise.
 * - If preflight failed once, all later callers fail immediately with
 *   the same error.
 */
const preflight = async (): Promise<void> => {
  if (preflightError !== null) {
    throw preflightError
  }

  if (preflightPromise === null) {
    preflightPromise = waitForEvmJsonRpcReady().catch((err) => {
      preflightError = err
      throw err
    })
  }

  await preflightPromise
}

// Hard-fail early at module load for suites importing testdeps.ts.
const options = localnetOptions(JSON_RPC_ENDPOINT)
export const fastLocalnet = options !== undefined
await preflight()
const provider = new ethers.JsonRpcProvider(
  JSON_RPC_ENDPOINT,
  undefined,
  options,
)

const TEST_TIMEOUT = Number(process.env.TEST_TIMEOUT) || 15000
const TX_WAIT_TIMEOUT = Number(process.env.TX_WAIT_TIMEOUT) || 8000

async function waitForSenderSlot() {
  const block = await provider.getBlockNumber()
  const deadline = performance.now() + TEST_TIMEOUT
  do {
    await Bun.sleep(fastLocalnet ? 10 : 250)
    if ((await provider.getBlockNumber()) > block) return
  } while (performance.now() < deadline)
  throw new Error(`Sender slots full, no new block after ${block}`)
}

const funder = Wallet.fromPhrase(process.env.MNEMONIC!, provider)

// Only parallel workers on a disposable localnet need separate signers.
async function fileWallet() {
  if (process.env.NIBIRU_E2E_PARALLEL !== "1") return funder
  if (!fastLocalnet || (await provider.getNetwork()).chainId !== 6930n) {
    throw new Error("Parallel E2E requires the fast loopback localnet")
  }
  const wallet = Wallet.createRandom().connect(provider)
  const deadline = performance.now() + TEST_TIMEOUT
  let tx
  while (!tx) {
    try {
      tx = await funder.sendTransaction({
        to: wallet.address,
        value: ethers.parseEther("2000"),
        gasLimit: 50_000n,
      })
    } catch (error) {
      const rejected =
        /invalid nonce|nonce slot already occupied|sender slot limit reached/i
      if (performance.now() >= deadline || !rejected.test(String(error)))
        throw error
      await Bun.sleep(25)
    }
  }
  const receipt = await tx.wait(1, TX_WAIT_TIMEOUT)
  if (receipt?.status !== 1) throw new Error(`Funding failed: ${tx.hash}`)
  return wallet
}

export const mnemonicWallet = await fileWallet()
export { JSON_RPC_ENDPOINT }

const account = new NonceRetryingSigner(mnemonicWallet, {
  maxAttempts: 4,
  waitForSenderSlot,
  onRetry: ({ attempt, maxAttempts, rejectedNonce, retryNonce }) => {
    console.log(
      `[nonceRetry:account] rejected nonce ${rejectedNonce}; retrying with ${retryNonce} after attempt ${attempt}/${maxAttempts}`,
    )
  },
})

export { account, provider, preflight, TEST_TIMEOUT, TX_WAIT_TIMEOUT }
