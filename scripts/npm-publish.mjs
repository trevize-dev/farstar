#!/usr/bin/env node
// Publishes one npm package from this repository if its version is not on
// the registry yet. Used by .github/workflows/publish.yml; safe to run by
// hand with --dry-run.
//
//   node scripts/npm-publish.mjs <package dir> [--dry-run]
//
// A dependency on the SDK by local path ("farstar": "file:...") is rewritten
// to the SDK's current version, and "private" is dropped, in the working
// copy only: run it in CI or on a clean checkout.
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";

const args = process.argv.slice(2);
const dryRun = args.includes("--dry-run");
const dir = args.find((a) => !a.startsWith("--"));
if (!dir) {
  console.error("usage: npm-publish.mjs <package dir> [--dry-run]");
  process.exit(2);
}

const root = resolve(new URL("..", import.meta.url).pathname);
const pkgPath = join(resolve(dir), "package.json");
const pkg = JSON.parse(readFileSync(pkgPath, "utf8"));
const sdk = JSON.parse(readFileSync(join(root, "sdk/typescript/package.json"), "utf8"));

function published(name, version) {
  try {
    const out = execFileSync("npm", ["view", `${name}@${version}`, "version"], {
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    });
    return out.trim() === version;
  } catch (err) {
    const text = `${err.stdout ?? ""}${err.stderr ?? ""}`;
    if (text.includes("E404")) return false;
    throw err;
  }
}

if (published(pkg.name, pkg.version)) {
  console.log(`${pkg.name}@${pkg.version} is already published: nothing to do`);
  process.exit(0);
}

let changed = false;
for (const field of ["dependencies", "peerDependencies"]) {
  const spec = pkg[field]?.[sdk.name];
  if (typeof spec === "string" && spec.startsWith("file:")) {
    if (!dryRun && !published(sdk.name, sdk.version)) {
      console.error(`${pkg.name} needs ${sdk.name}@${sdk.version}, which is not published yet`);
      process.exit(1);
    }
    pkg[field][sdk.name] = `^${sdk.version}`;
    changed = true;
  }
}
if (pkg.private) {
  delete pkg.private;
  changed = true;
}
if (changed) writeFileSync(pkgPath, `${JSON.stringify(pkg, null, 2)}\n`);

const cmd = ["publish", "--access", "public"];
if (dryRun) cmd.push("--dry-run");
console.log(`publishing ${pkg.name}@${pkg.version}${dryRun ? " (dry run)" : ""}`);
execFileSync("npm", cmd, { cwd: resolve(dir), stdio: "inherit" });
