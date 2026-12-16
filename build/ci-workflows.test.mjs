/** Protect the release/quality dependency graph and existing platform check contracts. */
import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";

const WORKFLOWS = Object.fromEntries(
  ["ci", "frontend", "backend", "release"].map((name) => [
    name,
    fs.readFileSync(
      new URL(`../.github/workflows/${name}.yml`, import.meta.url),
      "utf8",
    ),
  ]),
);

test("only main version increases or explicit retries reach a successful quality-gated release", () => {
  assert.match(WORKFLOWS.ci, /branches: \[main\]/);
  assert.match(WORKFLOWS.ci, /needs: \[release-rules, frontend, backend\]/);
  assert.match(
    WORKFLOWS.ci,
    /if: needs.release-rules.outputs.release == 'true'/,
  );
  assert.match(WORKFLOWS.ci, /uses: \.\/.github\/workflows\/release.yml/);
  assert.doesNotMatch(WORKFLOWS.release, /workflow_run:|workflow_dispatch:/);
  assert.match(WORKFLOWS.release, /workflow_call:/);
  assert.match(
    WORKFLOWS.release,
    /needs: \[context, desktop, android, relay\]/,
  );
  assert.match(WORKFLOWS.release, /cancel-in-progress: false/);
  assert.match(WORKFLOWS.release, /queue: max/);
  assert.doesNotMatch(WORKFLOWS.ci.split("jobs:")[0], /cancel-in-progress/);
  assert.match(WORKFLOWS.ci, /format\('release-\{0\}', github.run_id\)/);
});

test("frontend gates run and desktop Go tests use a stub embedded frontend instead of waiting", () => {
  for (const command of [
    "pnpm --dir tools/parity test",
    ...["typecheck", "lint", "format:check", "test", "build", "build:web"].map(
      (command) => `pnpm --dir frontend ${command}`,
    ),
  ])
    assert(WORKFLOWS.frontend.includes(command), command);
  for (const command of [
    "go test -count=1 -p 1 -timeout=10m ./...",
    "go vet ./...",
    "gofmt -l .",
    "./build/test-package-windows.ps1",
    "go test -count=1 -timeout=5m ./internal/relay ./cmd/yousage-relay ./internal/sync",
  ])
    assert(WORKFLOWS.backend.includes(command), command);
  assert.doesNotMatch(
    WORKFLOWS.backend,
    /download-artifact|frontend_artifact_id/,
  );
  assert(
    WORKFLOWS.backend.indexOf("touch frontend/dist/index.html") <
      WORKFLOWS.backend.indexOf("go test -count=1 -p 1"),
  );
  assert.doesNotMatch(
    Object.values(WORKFLOWS).join("\n"),
    /continue-on-error: true/,
  );
});

test("official Android signing and Relay smoke precede exact named artifact publication", () => {
  for (const secret of [
    "ANDROID_KEYSTORE_BASE64",
    "ANDROID_KEYSTORE_PASSWORD",
    "ANDROID_KEY_ALIAS",
    "ANDROID_KEY_PASSWORD",
  ]) {
    assert(WORKFLOWS.ci.includes(`${secret}: \${{ secrets.${secret} }}`));
    assert(WORKFLOWS.release.includes(`${secret}:\n        required: true`));
  }
  assert.match(WORKFLOWS.release, /-mode release -arch arm64/);
  assert.match(WORKFLOWS.release, /apksigner.*verify --print-certs/);
  assert.match(WORKFLOWS.release, /CN=Android Debug/);
  assert.match(WORKFLOWS.release, /Relay image smoke checks passed/);
  assert.doesNotMatch(WORKFLOWS.release, /--retry-connrefused/);
  const readiness = [
    "deadline=$((SECONDS + 60))",
    "until curl --fail",
    "python3 - <<'PY'",
  ].map((text) => WORKFLOWS.release.indexOf(text));
  assert(
    readiness.every(
      (index, order) =>
        index >= 0 && (order === 0 || index > readiness[order - 1]),
    ),
    "Relay smoke waits for a bounded readiness poll that survives connection resets",
  );
  assert.match(WORKFLOWS.release, /name: windows-release/);
  assert.match(WORKFLOWS.release, /name: android-release/);
  assert.match(WORKFLOWS.release, /name: relay-release/);
  assert.doesNotMatch(WORKFLOWS.release, /--clobber/);
  assert.match(
    WORKFLOWS.release,
    /artifact-ids: \$\{\{ needs.desktop.outputs.artifact_id \}\}/,
  );
  assert.match(
    WORKFLOWS.release,
    /artifact-ids: \$\{\{ needs.android.outputs.artifact_id \}\}/,
  );
  assert.match(
    WORKFLOWS.release,
    /artifact-ids: \$\{\{ needs.relay.outputs.artifact_id \}\}/,
  );
  assert.match(
    WORKFLOWS.release,
    /name: release-publication-\$\{\{ github.run_attempt \}\}/,
  );
  assert.match(WORKFLOWS.release, /if: steps.registry.outputs.push == 'true'/);
  assert(
    WORKFLOWS.release.indexOf("release-contract.mjs assets") <
      WORKFLOWS.release.indexOf("release-contract.mjs prepare"),
  );
  assert(
    WORKFLOWS.release.indexOf("release-contract.mjs prepare") <
      WORKFLOWS.release.indexOf("docker push"),
  );
  assert.match(WORKFLOWS.release, /release-contract.mjs verify/);
});

test("version consistency and release-note tests run once, in Release rules", () => {
  const workflows = Object.values(WORKFLOWS).join("\n");
  for (const command of [
    "node build/version.mjs check",
    "build/release-notes.test.mjs",
  ]) {
    assert.equal(workflows.split(command).length - 1, 1, command);
    assert(WORKFLOWS.ci.includes(command), command);
  }
});

test("packaging reuses cached wails3, Gradle and Windows Go modules", () => {
  assert.match(
    WORKFLOWS.release,
    /if: steps.cache_wails3.outputs.cache-hit != 'true'/,
  );
  assert.match(WORKFLOWS.release, /key: go-tools-.*-wails3-/);
  assert.match(WORKFLOWS.release, /cache: gradle/);
  for (const workflow of [WORKFLOWS.backend, WORKFLOWS.release]) {
    assert.match(workflow, /cache: false/);
    assert.match(workflow, /path: \$\{\{ steps.go_cache.outputs.modules \}\}/);
  }
});
