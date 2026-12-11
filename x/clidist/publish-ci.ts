import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { Command } from "commander";
import {
  GITHUB_REPOSITORY,
  TARGETS,
  parseVersion,
  prepareRelease,
  runCommand,
  type PreparedRelease,
} from "./src/nibiru-dist";

export function cliReleaseVersion(tag: string): string | undefined {
  const match = /^(hotfix\/)?v((?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?)$/.exec(tag);
  if (!match || match[0] !== tag) return undefined;
  const [, hotfix, version] = match;
  const prerelease = version.match(/-(.+)$/)?.[1];
  if (prerelease && (hotfix || prerelease.split(".").some((id) => /^0\d+$/.test(id)))) return undefined;
  return version;
}

export function npmDistTag(version: string, latest?: string): string {
  if (version.includes("-")) return "next";
  if (!latest) return "latest";
  const current = parseVersion(latest).core.split(".").map(BigInt);
  const candidate = version.split(".").map(BigInt);
  const difference = candidate.findIndex((part, index) => part !== current[index]);
  if (difference === -1 ? latest.includes("-") : candidate[difference] > current[difference]) return "latest";
  // npm rejects dist-tags that parse as SemVer ranges, including v2.22.
  return `release-${candidate[0]}.${candidate[1]}`;
}

async function registryVersion(name: string, versionOrTag: string): Promise<string | undefined> {
  const url = `https://registry.npmjs.org/${encodeURIComponent(name)}/${versionOrTag}`;
  const response = await fetch(url, { headers: { "Cache-Control": "no-cache" }, signal: AbortSignal.timeout(30_000) });
  if (response.status === 404) return undefined;
  if (!response.ok) throw new Error(`npm lookup for ${name}@${versionOrTag} failed with HTTP ${response.status}`);
  const manifest = await response.json();
  if (!manifest || typeof manifest !== "object" || !("version" in manifest) || typeof manifest.version !== "string") {
    throw new Error(`npm returned no version for ${name}@${versionOrTag}`);
  }
  return manifest.version;
}

const scope = "@nibiruchain/";
const packages = [...Object.keys(TARGETS).map((target) => `nibiru-${target}`), "nibiru"];

function tarball(prepared: PreparedRelease, name: string): string {
  const path = join(prepared.output, `nibiruchain-${name}-${prepared.distributionVersion}.tgz`);
  if (!prepared.tarballs.includes(path)) throw new Error(`Missing packed tarball ${path}`);
  return path;
}

async function smokeTest(prepared: PreparedRelease): Promise<void> {
  const directory = await mkdtemp(join(tmpdir(), "nibiru-npm-smoke-"));
  try {
    const install = await runCommand("npm", [
      "install", "--offline", "--ignore-scripts", "--no-audit", "--no-fund", "--no-package-lock",
      tarball(prepared, "nibiru"), tarball(prepared, `nibiru-linux-${process.arch}`),
    ], directory);
    if (install.code !== 0) throw new Error(`Packed npm install failed: ${install.stderr}`);
    const version = await runCommand(join(directory, "node_modules", ".bin", "nibiru"), ["version"], directory);
    if (version.code !== 0 || version.stdout.trim() !== prepared.version) {
      throw new Error(`Packed nibiru version check failed: expected ${prepared.version}, got ${version.stdout.trim()}\n${version.stderr.trim()}`);
    }
    console.log(`Packed nibiru reported ${version.stdout.trim()}`);
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
}

async function publish(tag: string, run: boolean): Promise<void> {
  const version = cliReleaseVersion(tag);
  if (!version) {
    console.log(`Skipping ${tag}: expected a CLI release tag`);
    return;
  }

  const pending: { name: string; distTag: string }[] = [];
  for (const name of packages) {
    const registryName = scope + name;
    if (await registryVersion(registryName, version) === version) {
      console.log(`Skipping ${registryName}@${version}: already on npm`);
      continue;
    }
    const latest = version.includes("-") ? undefined : await registryVersion(registryName, "latest");
    const distTag = npmDistTag(version, latest);
    console.log(`${run ? "Will publish" : "Dry run"} ${registryName}@${version} with --tag ${distTag}`);
    pending.push({ name, distTag });
  }
  if (pending.length === 0) return;

  const releaseUrl = `https://github.com/${GITHUB_REPOSITORY}/releases/tag/${encodeURIComponent(tag)}`;
  const prepared = await prepareRelease(releaseUrl);
  if (prepared.release.tagName !== tag || prepared.version !== version) {
    throw new Error(`Expected release ${tag} and archive version ${version}, got ${prepared.release.tagName} and ${prepared.version}`);
  }
  await smokeTest(prepared);
  if (!run) return;

  for (const { name, distTag } of pending) {
    const packageVersion = `${scope}${name}@${version}`;
    const result = await runCommand("npx", [
      "--yes", "npm@12.2.0", "publish", tarball(prepared, name), "--access", "public", "--tag", distTag,
    ]);
    if (result.code === 0) {
      console.log(`Published ${packageVersion} with --tag ${distTag}`);
    } else if (await registryVersion(scope + name, version) === version) {
      console.log(`Skipping ${packageVersion}: already on npm`);
    } else {
      throw new Error(`Publishing ${packageVersion} failed: ${result.stderr.trim() || result.stdout.trim()}`);
    }
  }
}

if (import.meta.main) {
  await new Command()
    .argument("<tag>", "exact GitHub CLI release tag")
    .option("--run", "publish to npm using GitHub Actions OIDC")
    .action((tag: string, options: { run?: boolean }) => publish(tag, options.run ?? false))
    .parseAsync()
    .catch((error: unknown) => {
      console.error(error instanceof Error ? error.message : error);
      process.exitCode = 1;
    });
}
