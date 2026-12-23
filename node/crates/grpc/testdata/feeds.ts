// Listens to a node as our apps do, and writes one JSON line for each thing that
// it gets. `feeds.py` runs it on two nodes and compares.
//
//   bun feeds.ts HOST:PORT RECIPIENT FILE [TYPE...]
//
// Each TYPE goes into sai-keeper's filter, next to its own types of events.
//
// "drop" on its input closes the connections, "back" opens them again, and "end"
// asks for the same heights over HTTP and stops.
import { appendFileSync } from "node:fs"
import { createInterface } from "node:readline"
import { Tendermint37Client, WebsocketClient } from "@cosmjs/tendermint-rpc"

const [host, recipient, file, ...types] = process.argv.slice(2)

// sai-keeper's event types (services/intent_live.go).
const sai = [
  ...["intent_trade", "market_order_requested", "market_order_filled"],
  ...["market_order_cancelled", "market_order_refunded", "update_tpsl"],
  ...["update_open_order_details", "close_trade", "trigger_trade/close_order"],
  ...["trigger_trade/register_trade", "store_trade", "user_close_order"],
  ...["adjust_trade_after_resize", "process_opening_fees"],
].map((name) => `wasm-sai/perp/${name}`)
const any = [...sai, ...types].map((type) => ({ type }))
const toRecipient = `transfer.recipient='${recipient}'`
const subscriptions = {
  "live-state": { query: "tm.event='NewBlockHeader'" },
  block: { query: "tm.event='NewBlock'" },
  tx: { query: "tm.event='Tx'" },
  "tx to recipient": { query: `tm.event='Tx' AND ${toRecipient}` },
  intents: { filter: { blocks: true, any } },
}

function write(from: string, value: unknown) {
  const text = JSON.stringify({ from, connection, value }, (_, v) => {
    if (typeof v === "bigint") return `${v}`
    return v instanceof Uint8Array ? Buffer.from(v).toString("hex") : v
  })
  appendFileSync(file, `${text}\n`)
}

let connection = 0
let wanted = true
let socket: WebSocket
let cosmjs: Tendermint37Client

// Opens the socket again whenever it closes, as sai-keeper does.
function listen() {
  connection += 1
  const own = new WebSocket(`ws://${host}/websocket`)
  socket = own
  own.onopen = () => {
    for (const [id, params] of Object.entries(subscriptions)) {
      const call = { jsonrpc: "2.0", id, method: "subscribe", params }
      own.send(JSON.stringify(call))
    }
  }
  own.onmessage = ({ data }) => write("socket", String(data))
  own.onclose = () => {
    write("closed", null)
    if (wanted) setTimeout(() => wanted && listen(), 300)
  }
}

async function listenWithCosmJs() {
  const onError = (error: unknown) => write("CosmJS error", `${error}`)
  cosmjs = await Tendermint37Client.create(
    new WebsocketClient(`ws://${host}`, onError),
  )
  const streams = {
    block: cosmjs.subscribeNewBlock(),
    header: cosmjs.subscribeNewBlockHeader(),
    tx: cosmjs.subscribeTx(),
    "tx to recipient": cosmjs.subscribeTx(toRecipient),
  }
  for (const [name, stream] of Object.entries(streams)) {
    stream.subscribe({
      next: (event) => write(`CosmJS ${name}`, event),
      error: (error) => write(`CosmJS ${name} error`, `${error}`),
      complete: () => write(`CosmJS ${name} complete`, null),
    })
  }
}

async function call(method: string, params: object) {
  const body = JSON.stringify({ jsonrpc: "2.0", id: 1, method, params })
  const headers = { "Content-Type": "application/json" }
  const answer = await fetch(`http://${host}`, { method: "POST", body, headers })
  return answer.text()
}

/** What an indexer reads to fill a gap, for all heights from the first event. */
async function readHeights(first: number, last: number) {
  const http = await Tendermint37Client.connect(`http://${host}`)
  for (let height = first; height <= last; height++) {
    const at = { height: `${height}` }
    write("block", await call("block", at))
    write("block_results", await call("block_results", at))
    write("CosmJS block_results", await http.blockResults(height))
  }
  const query = `tx.height>=${first} AND tx.height<=${last}`
  for (const order_by of ["asc", "desc"]) {
    const page = { query, per_page: "100", order_by }
    write(`tx_search ${order_by}`, await call("tx_search", page))
  }
  const found = await http.txSearchAll({ query })
  write("CosmJS tx_search", found)
  const byRecipient = await http.txSearchAll({ query: toRecipient })
  write("CosmJS tx_search to recipient", byRecipient)
}

listen()
await listenWithCosmJs()
for await (const line of createInterface({ input: process.stdin })) {
  const [command, first, last] = line.split(" ")
  if (command === "drop") {
    wanted = false
    socket.close()
    cosmjs.disconnect()
  } else if (command === "back") {
    wanted = true
    listen()
    await listenWithCosmJs()
  } else {
    await readHeights(Number(first), Number(last))
    process.exit(0)
  }
  console.log(command)
}
