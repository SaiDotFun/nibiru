import { config } from "dotenv"
import { ethers, parseEther, Wallet, type HDNodeWallet } from "ethers"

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
 * Poll `eth_blockNumber` until the chain has a block, or throw after timeout.
 * `eth_chainId` answers from the config, also before the first block.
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
await preflight()

const provider: ethers.JsonRpcProvider = await (async () => {
  await preflight()
  // Ethers polls every 4 s and caches reads for 250 ms by default. Both span
  // many localnet blocks, so waits would be slow and reads could be stale.
  return new ethers.JsonRpcProvider(JSON_RPC_ENDPOINT, undefined, {
    pollingInterval: 25,
    cacheTimeout: -1,
  })
})()

const TEST_TIMEOUT = Number(process.env.TEST_TIMEOUT) || 15000
const TX_WAIT_TIMEOUT = Number(process.env.TX_WAIT_TIMEOUT) || 8000
/** How often to poll the chain for a result that lands with a block. */
const POLL_INTERVAL_MS = 25
const LOCALNET_EVM_CHAIN_ID = 6930n

/** Call `read` until `done` accepts its value, or throw after the timeout. */
const pollUntil = async <T>(
  label: string,
  read: () => Promise<T>,
  done: (value: T) => boolean,
  timeoutMs = TX_WAIT_TIMEOUT,
): Promise<T> => {
  const deadline = Date.now() + timeoutMs
  while (true) {
    const value = await read()
    if (done(value)) return value
    if (Date.now() >= deadline) {
      throw new Error(`[pollUntil:${label}] timed out after ${timeoutMs}ms`)
    }
    await new Promise((resolve) => setTimeout(resolve, POLL_INTERVAL_MS))
  }
}

/** Rejections that prove the node did not accept the funding transaction. */
const FUNDING_RACE = /invalid nonce|nonce slot|nonce gap|sender slot limit/i

/**
 * Create a wallet and fund it from the genesis account of `MNEMONIC`.
 *
 * Test files run in parallel processes that share the genesis account, so two
 * of them can pick the same nonce. The node rejects all but one, and the
 * others read the nonce again.
 */
const newFundedWallet = async (funder: HDNodeWallet) => {
  const wallet = Wallet.createRandom().connect(provider)
  const hash = await pollUntil(
    "fund wallet",
    async () => {
      const nonce = await provider.getTransactionCount(funder, "pending")
      try {
        const tx = await funder.sendTransaction({
          to: wallet,
          value: parseEther("2000"),
          gasLimit: 50_000n,
          nonce,
        })
        return tx.hash
      } catch (error) {
        if (!FUNDING_RACE.test(JSON.stringify(error) + error)) throw error
        return null
      }
    },
    (hash) => hash !== null,
    TEST_TIMEOUT,
  )
  const receipt = await pollUntil(
    `funding receipt ${hash}`,
    () => provider.getTransactionReceipt(hash!),
    (receipt) => receipt !== null,
  )
  if (receipt!.status !== 1) throw new Error(`funding tx ${hash} failed`)
  return wallet
}

/**
 * `mnemonicWallet` signs for this test file. Every file loads this module in
 * its own process and gets its own wallet, so files never share a nonce. On
 * other networks it is the `MNEMONIC` account itself, so that a run against
 * testnet does not send funds to a throwaway wallet.
 *
 * `x/cli/localnet.sh` funds the `MNEMONIC` account in genesis.
 */
const mnemonicWallet: HDNodeWallet = await (async () => {
  const funder = Wallet.fromPhrase(process.env.MNEMONIC!, provider)
  const { chainId } = await provider.getNetwork()
  return chainId === LOCALNET_EVM_CHAIN_ID ? newFundedWallet(funder) : funder
})()

/** The funded signer of this test file, with nonces assigned locally. */
const account = new NonceRetryingSigner(mnemonicWallet, {
  onRetry: ({ attempt, maxAttempts, rejectedNonce, retryNonce }) => {
    console.log(
      `[nonceRetry:account] rejected nonce ${rejectedNonce}; retrying with ${retryNonce} after attempt ${attempt}/${maxAttempts}`,
    )
  },
})

export {
  account,
  JSON_RPC_ENDPOINT,
  mnemonicWallet,
  pollUntil,
  preflight,
  provider,
  TEST_TIMEOUT,
  TX_WAIT_TIMEOUT,
}
