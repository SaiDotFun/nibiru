#!/usr/bin/env bun
/**
 * OpenAPI/Swagger Generator for Nibiru gRPC-Gateway
 *
 * Overview
 * - Discovers proto service entrypoints (query.proto / service.proto).
 * - Runs `buf generate` with `proto/buf-gen-swagger.yaml` per file.
 * - Writes per-service Swagger JSON to `dist/openapi/*.swagger.json`.
 *
 * Prerequisites
 * - Tools on PATH: `buf`, `bun`, `protoc-gen-swagger` (go.mod `tool` block).
 *
 * Quick Start
 *   $ just gen-proto-openapi
 *   # or
 *   $ bun proto/buf-gen-swagger.ts
 *
 * Inputs & Config
 * - Proto roots:      ./proto and ./lib/cosmos-sdk/proto, each with its buf.yaml
 * - Buf template:     ./proto/buf-gen-swagger.yaml (swagger plugin options)
 * - Output root:      ./dist/openapi
 * - Temporary file:   ./dist/openapi/api.swagger.json (renamed per target)
 *
 * Outputs
 * - Per-service JSON: dist/openapi/<pkg>.<version>.<name>.swagger.json
 *   e.g. `nibiru.oracle.v1.query.swagger.json`
 *
 * What This Script Does
 * 1) Validates required tools.
 * 2) Finds all `query.proto`/`service.proto` under `./proto`, plus the
 *    allowlisted Cosmos SDK services.
 * 3) Runs `buf generate` per file and moves the merged output to a unique name.
 *
 * Extending
 * - To include additional entrypoints, tweak `getProtoServiceFiles` or
 *   update `buf-gen-swagger.yaml` options (e.g., tags, enums_as_ints).
 **/
import { join, relative } from "path"
import { bash, type BashOut } from "@uniquedivine/bash"
import { newClog } from "@uniquedivine/jiyuu"
import Bun from "bun"

const cfg = (() => {
	// Bun exposes import.meta.dir for module directory
	const moduleDir = (import.meta as unknown as { dir?: string }).dir ?? "."
	const dirNibiruRepo = join(moduleDir, "..")
	const nibiru = (relPath: string) => join(dirNibiruRepo, relPath)
	const obj = {
		dirNibiruRepo,
		dirNibiruProto: nibiru("proto"),
		dirCosmosProto: nibiru("lib/cosmos-sdk/proto"),
		outPath: nibiru("dist"),
		outOpenapi: nibiru("dist/openapi"),
		bufGenYaml: nibiru("proto/buf-gen-swagger.yaml"),
	}
	return obj
})()

const moduleUrl: string = ((import.meta as unknown as { url?: string })?.url ?? "buf-gen-swagger.ts")
const { clog, cerr, clogCmd } = newClog(
	moduleUrl.includes("/") ? moduleUrl.split("/").pop()! : moduleUrl,
)

const requireTools = (): void => {
	const tools = ["buf", "bun", "protoc-gen-swagger"]

	for (const [_, tool] of tools.entries()) {
		if (Bun.which(tool) == null) {
			throw new Error(`Tool "${tool}" is missing and not on the $PATH`)
		}
	}
}

// ---------------------------------------------------

/** Runs a command with the working directory as the Nibiru repo. */
const runAtPath = async (cmd: string, path: string): Promise<BashOut> => {
	const wrapped = `( cd "${path}" && ${cmd} )`
	clogCmd(wrapped)
	return await bash(wrapped)
}

// Helper: flatten path separators → dots (dir/dir/file.proto → dir.dir.file.proto)
const flatFromRel = (rel: string) => rel.replaceAll("/", ".")

// Limit Cosmos SDK generation to selected services only
const COSMOS_ALLOWLIST_REL: string[] = [
	"cosmos/bank/v1beta1/query.proto",
	"cosmos/auth/v1beta1/query.proto",
	"cosmos/tx/v1beta1/service.proto",
]

const resolveExistingPaths = async (
	rootDir: string,
	relPaths: string[],
): Promise<string[]> => {
	const out: string[] = []
	for (const rel of relPaths) {
		const abs = join(rootDir, rel)
		if (await Bun.file(abs).exists()) {
			out.push(abs)
		}
	}
	return out
}

const protoGen = async () => {
	await bash(`mkdir -p ${cfg.outOpenapi}`)
	const nibiruRoot = cfg.dirNibiruProto
	const cosmosRoot = cfg.dirCosmosProto

	const nibiruFiles = await getProtoServiceFiles(nibiruRoot)
	const cosmosFiles = await resolveExistingPaths(cosmosRoot, COSMOS_ALLOWLIST_REL)
	const protoFiles = Array.from(new Set([...nibiruFiles, ...cosmosFiles]))
	clog(
		`Found ${protoFiles.length} proto service files (nibiru: ${nibiruFiles.length}, cosmos-allowlisted: ${cosmosFiles.length})`,
	)
	clog("Cosmos allowlist:")
	COSMOS_ALLOWLIST_REL.forEach((p) => clog(`  ${join(cosmosRoot, p)}`))
	clog("Resolved files:")
	protoFiles.forEach((p) => clog(`  ${p}`))

	for (const abs of protoFiles) {
		// Make module-relative path for --path
		// rel:       e.g., nibiru/oracle/v1/query.proto
		// flatNoExt: e.g., nibiru.oracle.v1.query
		// tmpOut:        , plugin always writes here
		// dstOut:    e.g., nibiru.oracle.v1.query.swagger.json
		const roots = [nibiruRoot, cosmosRoot]
		const baseRoot = roots.find((r) => abs.startsWith(r)) ?? nibiruRoot
		const rel = relative(baseRoot, abs)
		const flatNoExt = flatFromRel(rel).replace(/\.proto$/, "")
		const tmpOut = join(cfg.outOpenapi, "api.swagger.json")
		const dstOut = join(cfg.outOpenapi, `${flatNoExt}.swagger.json`)

		// Clean any previous tmp
		if (await Bun.file(tmpOut).exists()) {
			await Bun.file(tmpOut).delete()
		}

		// Show exactly what will run
		const cmd = [
			"buf generate .",
			`--path "${rel}"`,
			`--template "${cfg.bufGenYaml}"`,
			`-o "${cfg.outPath}"`,
		].join(" ")
		clogCmd(cmd)

		// Run from the module root: --path is relative to it, and buf reads its
		// buf.yaml.
		await runAtPath(cmd, baseRoot)

		// Move the single generated file to unique, flat name
		if (!(await Bun.file(tmpOut).exists())) {
			cerr(`WARN: expected ${tmpOut} not found for ${rel}`)
			continue
		}
		await bash(`mv "${tmpOut}" "${dstOut}"`)
		clog(`Moved -> ${dstOut}`)

		// Quick listing to validate
		await bash(`ls -lah "${cfg.outOpenapi}" | sed 's/^/    /'`)
	}

	clog("Done. All per-file outputs in:", cfg.outOpenapi)
	await bash(
		`find "${cfg.outOpenapi}" -maxdepth 1 -type f -name '*.swagger.json' -print`,
	)
}

const getProtoServiceFiles = async (
	...protoDirs: string[]
): Promise<string[]> => {
	const results: string[] = []
	for (const dir of protoDirs) {
		const out = (
			await bash(`
find "${dir}" \
  -type f \\( -name 'query.proto' -o -name 'service.proto' \\) -print
`)
		).stdout
			.split("\n")
			.filter(
				(fname) =>
					fname.endsWith("query.proto") || fname.endsWith("service.proto"),
			)
		results.push(...out)
	}
	// de-dup in case paths overlap
	return Array.from(new Set(results)).filter(Boolean)
}

// ---------------------------------------------------

const main = async (): Promise<void> => {
	requireTools()
	await protoGen()
}

main()
