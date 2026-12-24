import { expect, test } from "bun:test";
import { cliReleaseVersion, npmDistTag } from "../publish-ci";

test("accepts exact CLI tags and skips other release families", () => {
  expect(cliReleaseVersion("v2.23.0")).toBe("2.23.0");
  expect(cliReleaseVersion("v2.25.0-rc.2")).toBe("2.25.0-rc.2");
  expect(cliReleaseVersion("hotfix/v2.19.0")).toBe("2.19.0");
  for (const tag of ["lib/wasmvm/v1.13.2", "sai-wasm-optimizer/v1.2.3", "v2.25.0-rc.02", "hotfix/v2.19.0-rc.1"]) {
    expect(cliReleaseVersion(tag)).toBeUndefined();
  }
});

test("uses SemVer and keeps latest from moving backward", () => {
  expect(npmDistTag("2.25.0-rc.2", "2.21.2")).toBe("next");
  expect(npmDistTag("2.22.0-rc.1")).toBe("next");
  expect(npmDistTag("2.23.0")).toBe("latest");
  expect(npmDistTag("2.23.0", "2.9.99")).toBe("latest");
  expect(npmDistTag("2.23.0", "2.23.0-rc.1")).toBe("latest");
  expect(npmDistTag("2.22.1", "2.23.0")).toBe("release-2.22");
  expect(npmDistTag("2.22.1", "3.0.0")).toBe("release-2.22");
});
