import { wnibiCaller } from "@nibiruchain/evm-core"
import {
  ContractFactory,
  ContractTransactionResponse,
  parseEther,
  toBigInt,
  TransactionReceipt,
  TransactionResponse,
  Wallet,
  type TransactionRequest,
} from "ethers"

import WNIBI_JSON from "../../embeds/artifacts/contracts/WNIBI.sol/WNIBI.json"
import {
  EventsEmitter__factory,
  InifiniteLoopGas__factory,
  SendNibi__factory,
  TestERC20__factory,
  TransactionReverter__factory,
} from "../types"
import { account, fastLocalnet, provider, TX_WAIT_TIMEOUT } from "./testdeps"
import { traceTx } from "./trace"

export const alice = Wallet.createRandom()

export const hexify = (x: number): string => {
  return "0x" + x.toString(16)
}

export const INTRINSIC_TX_GAS: bigint = 21000n

type TxResLite = {
  hash: string
  from: string
  to: string | null
  nonce: number
  type: number
  chainId: string
  value: string
  gasLimit: string
  maxPriorityFeePerGas: string | null
  maxFeePerGas: string | null
  blockNumber: number | null
  blockHash: string | null
  data: string
}

export const txResultLite = (
  txResponse: TransactionResponse | ContractTransactionResponse,
): TxResLite => {
  return {
    hash: txResponse.hash,
    from: txResponse.from,
    to: txResponse.to,
    nonce: txResponse.nonce,
    type: txResponse.type,
    chainId: txResponse.chainId.toString(),
    value: txResponse.value.toString(),
    gasLimit: txResponse.gasLimit.toString(),
    maxPriorityFeePerGas:
      txResponse.maxPriorityFeePerGas === null
        ? null
        : txResponse.maxPriorityFeePerGas.toString(),
    maxFeePerGas:
      txResponse.maxFeePerGas === null
        ? null
        : txResponse.maxFeePerGas.toString(),
    blockNumber: txResponse.blockNumber,
    blockHash: txResponse.blockHash,
    data: txResponse.data,
  }
}

type WaitForTxReceiptOptions = {
  label?: string
  requireSuccess?: boolean
}

type TxWaitInput = string | TransactionResponse | ContractTransactionResponse

const txHashOf = (tx: TxWaitInput): string => {
  return typeof tx === "string" ? tx : tx.hash
}

export const txWait = async (
  tx: TxWaitInput,
  options: WaitForTxReceiptOptions = {},
): Promise<TransactionReceipt> => {
  const normalizedTxHash = txHashOf(tx).trim()
  if (normalizedTxHash.length === 0) {
    throw new Error("txWait received an empty tx hash")
  }

  const label = options.label ?? "tx"
  const startedAt = performance.now()
  const elapsed = () => Math.round(performance.now() - startedAt)
  let polls = 0
  let receipt: TransactionReceipt | null = null
  let timedOut = false
  try {
    while (true) {
      polls++
      receipt = await provider.getTransactionReceipt(normalizedTxHash)
      if (receipt) break
      if (elapsed() >= TX_WAIT_TIMEOUT) {
        timedOut = true
        throw new Error(
          `[txWait:${label}] timed out after ${elapsed()}ms and ${polls} queries for ${normalizedTxHash}`,
        )
      }
      await Bun.sleep(fastLocalnet ? 10 : 250)
    }
    // ContractTransactionResponse.wait decodes events using the contract ABI.
    if (typeof tx !== "string") receipt = (await tx.wait(0)) ?? receipt
    if ((options.requireSuccess ?? true) && receipt.status !== 1) {
      throw new Error(
        `transaction execution reverted: [txWait:${label}] tx=${normalizedTxHash} block=${receipt.blockNumber} status=${receipt.status}`,
      )
    }
    return receipt
  } finally {
    traceTx({
      label,
      txHash: normalizedTxHash,
      nonce: typeof tx === "string" ? undefined : tx.nonce,
      polls,
      elapsedMs: elapsed(),
      block: receipt?.blockNumber,
      gasUsed: receipt?.gasUsed.toString(),
      status: receipt?.status,
      outcome: timedOut
        ? "timeout"
        : !receipt
          ? "rpc_error"
          : receipt.status === 1
            ? "confirmed"
            : "reverted",
    })
  }
}

export const deployContractTestERC20 = async () => {
  const factory = new TestERC20__factory(account)
  const contract = await factory.deploy()
  await txWait(contract.deploymentTransaction()!, { label: "deploy TestERC20" })
  return contract
}

export const deployContractSendNibi = async () => {
  const factory = new SendNibi__factory(account)
  const contract = await factory.deploy()
  await txWait(contract.deploymentTransaction()!, { label: "deploy SendNibi" })
  return contract
}

export const deployContractInfiniteLoopGas = async () => {
  const factory = new InifiniteLoopGas__factory(account)
  const contract = await factory.deploy()
  await txWait(contract.deploymentTransaction()!, {
    label: "deploy InfiniteLoopGas",
  })
  return contract
}

export const deployContractEventsEmitter = async () => {
  const factory = new EventsEmitter__factory(account)
  const contract = await factory.deploy()
  await txWait(contract.deploymentTransaction()!, {
    label: "deploy EventsEmitter",
  })
  return contract
}

export const deployContractTransactionReverter = async () => {
  const factory = new TransactionReverter__factory(account)
  const contract = await factory.deploy()
  await txWait(contract.deploymentTransaction()!, {
    label: "deploy TransactionReverter",
  })
  return contract
}

export const sendTestNibi = async () => {
  const transaction: TransactionRequest = {
    gasLimit: toBigInt(100e3),
    to: alice,
    value: parseEther("0.01"),
  }
  const txResponse = await account.sendTransaction(transaction)
  await txWait(txResponse, { label: "sendTestNibi" })
  return txResponse
}

export type WNIBI = ReturnType<typeof wnibiCaller>
export type DeploymentTx = {
  deploymentTransaction(): ContractTransactionResponse
}
export const deployContractWNIBI = async (): Promise<{
  contract: WNIBI & DeploymentTx
}> => {
  const { abi, bytecode } = WNIBI_JSON
  const factory = new ContractFactory(abi, bytecode, account)
  const contract = await factory.deploy()
  await txWait(contract.deploymentTransaction()!, { label: "deploy WNIBI" })
  return { contract: contract as unknown as WNIBI & DeploymentTx }
}

export const numberToHex = (num: Number) => {
  return "0x" + num.toString(16)
}
