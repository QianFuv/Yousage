/** Protect the unified CI stage graph and existing platform check contracts. */
import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";

const WORKFLOW_DIRECTORY = new URL("../.github/workflows/", import.meta.url);
const WORKFLOWS = Object.fromEntries(
  ["ci", "backend", "frontend", "package", "release"].map((name) => [
    name,
    fs.readFileSync(new URL(`${name}.yaml`, WORKFLOW_DIRECTORY), "utf8"),
  ]),
);

/**
 * Return the source of one top-level job in a workflow.
 *
 * @param workflow - The workflow source.
 * @param id - The job id.
 * @returns The job block, from its id line to the next job.
 */
function job(workflow, id) {
  const start = workflow.indexOf(`\n  ${id}:\n`);
  assert(start >= 0, `Missing job ${id}`);
  const end = workflow
    .slice(start + 1)
    .search(/\n {2}(?:# .*\n {2})?[a-z-]+:\n/);
  return end < 0
    ? workflow.slice(start)
    : workflow.slice(start, start + 1 + end);
}

/**
 * Assert that every text occurs in a source, in the given order.
 *
 * @param source - The source to search.
 * @param texts - The texts that must appear in order.
 * @param message - The assertion message.
 */
function assertOrder(source, texts, message) {
  const positions = texts.map((text) => source.indexOf(text));
  assert(
    positions.every(
      (position, order) =>
        position >= 0 && (order === 0 || position > positions[order - 1]),
    ),
    message,
  );
}

test("the workflow set and stage graph match the unified sibling layout", () => {
  assert.deepEqual(fs.readdirSync(WORKFLOW_DIRECTORY).sort(), [
    "backend.yaml",
    "ci.yaml",
    "frontend.yaml",
    "package.yaml",
    "release.yaml",
  ]);
  for (const [name, title] of [
    ["ci", "CI"],
    ["backend", "Backend"],
    ["frontend", "Frontend"],
    ["package", "Package"],
    ["release", "Release"],
  ])
    assert.match(WORKFLOWS[name], new RegExp(`^name: ${title}\\n`));
  for (const name of ["backend", "frontend", "package", "release"]) {
    assert.match(WORKFLOWS[name], /on:\n {2}workflow_call:/);
    assert.doesNotMatch(WORKFLOWS[name], /workflow_run:|workflow_dispatch:/);
  }
  assert.match(WORKFLOWS.ci, /branches: \[main\]/);
  assert.match(
    WORKFLOWS.ci,
    /version:\n {8}description: Publish or retry the VERSION checked in on main\n {8}required: true/,
  );
  assert.match(
    WORKFLOWS.ci.split("jobs:")[0],
    /group: ci-\$\{\{ github.event.pull_request.number && format\('pr-\{0\}', github.event.pull_request.number\) \|\| github.run_id \}\}\n {2}cancel-in-progress: true/,
  );
  for (const [id, name, workflow] of [
    ["backend", "Backend", "backend"],
    ["frontend", "Frontend", "frontend"],
    ["package", "Package", "package"],
  ]) {
    const block = job(WORKFLOWS.ci, id);
    assert.match(
      block,
      new RegExp(`name: ${name}\\n {4}needs: release-rules\\n`),
    );
    assert.match(
      block,
      new RegExp(`uses: ./.github/workflows/${workflow}.yaml`),
    );
  }
  assert.match(
    job(WORKFLOWS.ci, "package"),
    /release: \$\{\{ needs.release-rules.outputs.release == 'true' \}\}/,
  );
  const release = job(WORKFLOWS.ci, "release");
  assert.match(release, /needs: \[release-rules, backend, frontend, package\]/);
  assert.match(release, /if: needs.release-rules.outputs.release == 'true'/);
  assert.match(release, /uses: .\/.github\/workflows\/release.yaml/);
  assert.match(release, /secrets: inherit/);
  assert.match(job(WORKFLOWS.backend, "linux"), /name: Go Linux/);
  assert.match(job(WORKFLOWS.backend, "windows"), /name: Go Windows/);
  assert.match(job(WORKFLOWS.frontend, "frontend"), /name: Frontend checks/);
  assertOrder(
    WORKFLOWS.release,
    [
      "  context:\n    name: Validate version and source",
      "  publish:\n    name: Publish release",
      "  promote:\n    name: Update latest pointers",
      "  complete:\n    name: Confirm complete release",
    ],
    "Release jobs keep the unified order",
  );
  assert.match(WORKFLOWS.release, /cancel-in-progress: false/);
  assert.match(WORKFLOWS.release, /queue: max/);
});

test("frontend gates run and desktop Go tests use a stub embedded frontend instead of waiting", () => {
  assert.match(job(WORKFLOWS.frontend, "frontend"), /runs-on: ubuntu-24.04/);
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
  ])
    assert(job(WORKFLOWS.backend, "windows").includes(command), command);
  assert(
    job(WORKFLOWS.backend, "linux").includes(
      "go test -count=1 -timeout=5m ./internal/relay ./cmd/yousage-relay ./internal/sync",
    ),
  );
  assert.doesNotMatch(
    WORKFLOWS.backend,
    /download-artifact|frontend_artifact_id/,
  );
  assertOrder(
    WORKFLOWS.backend,
    ["touch frontend/dist/index.html", "go test -count=1 -p 1"],
    "Windows Go tests embed a stub frontend",
  );
  assert.doesNotMatch(
    Object.values(WORKFLOWS).join("\n"),
    /continue-on-error: true/,
  );
});

test("Package builds every platform each run and signs Android only for releases", () => {
  assert.match(
    WORKFLOWS.package,
    /release:\n {8}description: .*\n {8}required: false\n {8}type: boolean\n {8}default: false/,
  );
  for (const secret of [
    "ANDROID_KEYSTORE_BASE64",
    "ANDROID_KEYSTORE_PASSWORD",
    "ANDROID_KEY_ALIAS",
    "ANDROID_KEY_PASSWORD",
  ])
    assert(WORKFLOWS.package.includes(`${secret}:\n        required: false`));
  for (const [id, name, artifact] of [
    ["windows", "Windows portable", "package-windows"],
    ["android", "Android APK", "package-android"],
    ["relay", "Relay image", "package-relay"],
  ]) {
    const block = job(WORKFLOWS.package, id);
    assert.match(block, new RegExp(`name: ${name}\\n`));
    assert.doesNotMatch(block, /\n {4}(?:if|needs):/);
    assert.match(block, new RegExp(`name: ${artifact}\\n {10}overwrite: true`));
    assert.match(block, /Release version .* differs from checked-in version/);
  }
  const android = job(WORKFLOWS.package, "android");
  assertOrder(
    android,
    [
      "name: Restore signing key\n        id: restore_signing_key\n        if: inputs.release",
      "releases are never signed with a debug key",
      "-mode release -arch arm64",
      "verify --print-certs",
      '[ "$IS_RELEASE" = true ] && grep -q "CN=Android Debug"',
    ],
    "Release APKs require the official key and reject debug signatures",
  );
  assert.equal(
    android.split("${{ secrets.").length - 1,
    4,
    "Only the gated restore step and release-mode build receive signing secrets",
  );
  const relay = job(WORKFLOWS.package, "relay");
  assert.doesNotMatch(relay, /--retry-connrefused/);
  assertOrder(
    relay,
    [
      "deadline=$((SECONDS + 60))",
      "until curl --fail",
      "python3 - <<'PY'",
      "Relay image smoke checks passed",
      "docker save yousage-relay:ci",
    ],
    "Relay smoke waits for a bounded readiness poll that survives connection resets",
  );
});

test("Release publishes the same-run Package artifacts without rebuilding", () => {
  assert.doesNotMatch(
    WORKFLOWS.release,
    /docker build|go build|go run|pnpm|gradle|wails3|ANDROID_KEY/,
  );
  const publish = job(WORKFLOWS.release, "publish");
  assert.match(
    publish,
    /needs: context\n {4}if: needs.context.outputs.build == 'true'/,
  );
  assert.match(publish, /pattern: package-\*\n {10}path: .task\/release\n/);
  assert.doesNotMatch(publish, /merge-multiple|artifact-ids/);
  assert.match(publish, /.task\/release\/package-relay\/relay-image.tar.gz/);
  assert.match(
    publish,
    /name: release-publication-\$\{\{ github.run_attempt \}\}/,
  );
  assert.match(publish, /if: steps.registry.outputs.push == 'true'/);
  assert.doesNotMatch(WORKFLOWS.release, /--clobber/);
  assertOrder(
    publish,
    [
      "release-contract.mjs assets",
      "release-contract.mjs prepare",
      "docker push",
      "release-contract.mjs publish",
    ],
    "Assets are validated before any external write",
  );
  const complete = job(WORKFLOWS.release, "complete");
  assert.match(
    complete,
    /needs: \[context, publish, promote\]\n {4}if: always\(\)/,
  );
  assert.match(complete, /results.publish.result, "success"/);
  assert.match(complete, /release-contract.mjs verify/);
});

test("version consistency and release-note tests run once, in Release rules", () => {
  const workflows = Object.values(WORKFLOWS).join("\n");
  for (const command of [
    "node build/version.mjs check",
    "build/release-notes.test.mjs",
  ]) {
    assert.equal(workflows.split(command).length - 1, 1, command);
    assert(job(WORKFLOWS.ci, "release-rules").includes(command), command);
  }
});

test("packaging reuses cached wails3, Gradle and Windows Go modules", () => {
  const windows = job(WORKFLOWS.package, "windows");
  assertOrder(
    windows,
    [
      "key: go-tools-${{ runner.os }}-${{ runner.arch }}-",
      "-wails3-",
      "if: steps.cache_wails3.outputs.cache-hit != 'true'",
      "go install",
    ],
    "wails3 is installed only on a cache miss",
  );
  assert.match(job(WORKFLOWS.package, "android"), /cache: gradle/);
  for (const block of [windows, job(WORKFLOWS.backend, "windows")]) {
    assert.match(block, /git config --global core.autocrlf input/);
    assert.match(block, /cache: false/);
    assert.match(block, /path: \$\{\{ steps.go_cache.outputs.modules \}\}/);
  }
});
