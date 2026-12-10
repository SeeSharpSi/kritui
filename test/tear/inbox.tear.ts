import { assert, host, test } from "@anomaly/tear/mbt";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const REPO_ROOT = fileURLToPath(new URL("../..", import.meta.url));
const FIXTURE = join(REPO_ROOT, "node_modules/.cache/kritui-tear");

export interface Trial {
  readonly dir: string;
  readonly db: string;
}

export type Key = "a" | "b";
export type FixtureAction =
  | { op: "init" }
  | { op: "enqueue"; key: Key; text: string; delivery: "queue" | "steer" }
  | { op: "remove-preset" }
  | { op: "promote" }
  | { op: "snapshot" };

export type ToolPromptAction =
  | { op: "set-tool-prompt"; tool: string; text: string }
  | { op: "select-tool-prompts"; tools: string[] };
export type FixtureRequest = FixtureAction | ToolPromptAction;

export interface FixtureSnapshot {
  pending: { id: number; key: string; status: string }[];
  messages: { text: string; appends: string[] }[];
  selectedAppends: string[];
  availableAppends: string[];
  toolPrompts: Record<string, string>;
}

export async function freshTrial(): Promise<Trial> {
  const dir = await mkdtemp(join(process.env.TMPDIR || tmpdir(), "kritui-tear-inbox-"));
  const trial = { dir, db: join(dir, "trial.db") };
  try {
    await runFixture(trial, { op: "init" });
    return trial;
  } catch (error) {
    await closeTrial(trial);
    throw error;
  }
}

export async function runFixture<T>(trial: Trial, action: FixtureRequest): Promise<T> {
  const child = Bun.spawn([FIXTURE, trial.db], {
    cwd: REPO_ROOT,
    stdin: new Blob([JSON.stringify(action)]),
    stdout: "pipe",
    stderr: "pipe",
  });
  const [stdout, stderr, code] = await Promise.all([
    new Response(child.stdout).text(),
    new Response(child.stderr).text(),
    child.exited,
  ]);
  if (code !== 0) {
    throw new Error(`kritui-tear ${action.op} failed (${code}): ${stderr.trim() || stdout.trim()}`);
  }
  const body = stdout.trim();
  if (body === "") throw new Error(`kritui-tear ${action.op} returned no JSON; stderr: ${stderr.trim()}`);
  return JSON.parse(body) as T;
}

export async function closeTrial(trial: Trial): Promise<void> {
  await rm(trial.dir, { recursive: true, force: true });
}

const TEXT: Record<Key, string> = {
  a: "tear-inbox-preset-a: durable only once",
  b: "tear-inbox-preset-b: durable only once",
};

const ENQUEUE_A: FixtureAction = { op: "enqueue", key: "a", text: TEXT.a, delivery: "queue" };
const ENQUEUE_B: FixtureAction = { op: "enqueue", key: "b", text: TEXT.b, delivery: "queue" };
const REMOVE: FixtureAction = { op: "remove-preset" };
const PROMOTE: FixtureAction = { op: "promote" };

const fixture = host<Trial, FixtureAction, unknown, FixtureSnapshot>({
  open: () => freshTrial(),
  act: (trial, action) => runFixture(trial, action),
  observe: (trial) => runFixture<FixtureSnapshot>(trial, { op: "snapshot" }),
  close: (trial) => closeTrial(trial),
});

export default test<FixtureAction, undefined, { fixture: typeof fixture }>({
  id: "inbox-preset-lifecycle",
  maxSteps: 8,
  concurrency: 2,
  hosts: { fixture },
  choices(w) {
    const snap = w.snapshots.fixture;
    if (snap.pending.length > 0) {
      const action = snap.availableAppends.includes("brief") ? REMOVE : PROMOTE;
      return [{ action }, { action }];
    }
    return [{ action: ENQUEUE_A }, { action: ENQUEUE_B }];
  },
  act(w, action) {
    w.hosts.fixture.send(action);
  },
  reply(_w, sent, reply) {
    const action = sent.action;
    const body = reply as { receipt?: { id?: unknown; key?: unknown }; error?: unknown };
    if (action.op === "enqueue") {
      const id = body.receipt?.id;
      assert(
        (typeof id === "string" && id.length > 0) || (typeof id === "number" && Number.isFinite(id)),
        `enqueue-${action.key}-receipt-id`,
      );
      assert(body.receipt?.key === action.key, `enqueue-${action.key}-receipt-key`);
    } else if (action.op === "promote") {
      assert(body.error === undefined || body.error === "conflict", "promote-conflict-only");
    } else if (action.op === "remove-preset") {
      assert(body.error === undefined, "remove-preset-clean");
    }
  },
  check(w) {
    const snap = w.snapshots.fixture;
    for (const key of ["a", "b"] as const) {
      const marker = TEXT[key];
      const occurrences = snap.messages.reduce(
        (count, message) => count + message.text.split(marker).length - 1,
        0,
      );
      assert(occurrences <= 1, `durable-message-once-${key}`);
    }
    assert(
      snap.selectedAppends.every((id) => snap.availableAppends.includes(id)),
      "selected-appends-available",
      `selected ${JSON.stringify(snap.selectedAppends)} available ${JSON.stringify(snap.availableAppends)}`,
    );
  },
});
