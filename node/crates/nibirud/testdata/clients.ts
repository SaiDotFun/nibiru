// Uses a node through the TypeScript SDK, which is CosmJS underneath. Prints
// one JSON line for each step. `clients.py` runs it on two nodes and compares.
//
//   bun clients.ts address | bun clients.ts RPC_URL WASM_FILE RECIPIENT
import { readFileSync } from "node:fs"
import {
  newSignerFromMnemonic,
  NibiruQuerier,
  NibiruTxClient,
} from "@nibiruchain/nibijs"

// Throwaway, from the BIP-39 test vectors.
const words = [...Array(11).fill("abandon"), "about"].join(" ")
const signer = await newSignerFromMnemonic(words)
const [{ address }] = await signer.getAccounts()
const [url, wasm, recipient] = process.argv.slice(2)
if (url === "address") {
  console.log(address)
  process.exit(0)
}

let failed = false
async function step<T>(name: string, run: () => Promise<[T, unknown]>) {
  try {
    const [value, shown] = await run()
    console.log(JSON.stringify({ name, shown }))
    return value
  } catch (e) {
    failed = true
    const error = e instanceof Error ? `${e}\n${e.stack}` : String(e)
    console.log(JSON.stringify({ name, error: error.slice(0, 1500) }))
    return undefined
  }
}

const coins = (amount: string) => [{ denom: "unibi", amount }]
const fee = (gas: number) => ({
  amount: coins(String(gas / 10)),
  gas: String(gas),
})

const query = await NibiruQuerier.connect(url)
const tx = await NibiruTxClient.connectWithSigner(url, signer)
const balance = async (of: string) => (await query.getBalance(of, "unibi")).amount

await step("chain ID", async () => [0, await query.getChainId()])
await step("account", async () => [0, await query.getAccount(address)])
await step("transfer", async () => {
  const sent = await tx.sendTokens(address, recipient, coins("7"), fee(200_000))
  const { code, gasUsed, gasWanted } = sent
  return [0, { code, gasUsed: `${gasUsed}`, gasWanted: `${gasWanted}` }]
})
await step("balance of the recipient", async () => [0, await balance(recipient)])
await step("find the transfer", async () => {
  const found = await query.searchTx(`transfer.recipient='${recipient}'`)
  return [0, found.map(({ code }) => code)]
})

const code = await step("store a contract", async () => {
  const stored = await tx.wasmClient.upload(
    address,
    readFileSync(wasm),
    fee(20_000_000),
  )
  return [stored.codeId, { id: stored.codeId, checksum: stored.checksum }]
})
const contract = await step("create it", async () => {
  if (code === undefined) throw "no code"
  const { contractAddress } = await tx.wasmClient.instantiate(
    address,
    code,
    { verifier: address, beneficiary: recipient },
    "escrow",
    fee(2_000_000),
    { funds: coins("100") },
  )
  return [contractAddress, contractAddress]
})
await step("query it", async () => {
  if (!contract) throw "no contract"
  return [0, await query.wasmClient.queryContractSmart(contract, { verifier: {} })]
})
await step("call it", async () => {
  if (!contract) throw "no contract"
  const { events, gasUsed } = await tx.wasmClient.execute(
    address,
    contract,
    { release: {} },
    fee(1_000_000),
  )
  const types = events.map(({ type }) => type)
  return [0, { types, gasUsed: `${gasUsed}` }]
})
await step("balance after the call", async () => [0, await balance(recipient)])
process.exit(failed ? 1 : 0)
