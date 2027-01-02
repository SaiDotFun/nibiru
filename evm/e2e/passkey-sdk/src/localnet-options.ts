// ethers normally caches reads for 250 ms and polls every four seconds.
// A 25 ms localnet can commit several nonce changes in one cache window.
export function localnetOptions(endpoint: string) {
  if (process.env.NIBIRU_E2E_FAST !== "1") return undefined
  if (
    !["127.0.0.1", "localhost", "[::1]"].includes(new URL(endpoint).hostname)
  ) {
    throw new Error("NIBIRU_E2E_FAST requires a loopback RPC endpoint")
  }
  return { cacheTimeout: -1, batchStallTime: 1, pollingInterval: 25 }
}
