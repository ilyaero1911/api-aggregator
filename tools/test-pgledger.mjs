import { PGlite } from "@electric-sql/pglite";
import { PGLiteSocketServer } from "@electric-sql/pglite-socket";
import { mkdtemp, readdir, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { URLSearchParams } from "node:url";
import { spawn } from "node:child_process";
import Ajv2020 from "ajv/dist/2020.js";
import addFormats from "ajv-formats";

const directory = await mkdtemp(join(tmpdir(), "gateway-pgledger-"));
const db = await PGlite.create();
const server = new PGLiteSocketServer({
  db,
  path: join(directory, ".s.PGSQL.5432"),
  maxConnections: 8,
});
try {
  for (const name of (await readdir("deploy/migrations"))
    .filter((name) => name.endsWith(".sql"))
    .sort()) {
    await db.exec(
      (await readFile("deploy/migrations/" + name, "utf8")).split(
        "-- +goose Down",
      )[0],
    );
  }
  await db.exec(await readFile("deploy/seed.sql", "utf8"));
  await server.start();
  const params = new URLSearchParams({
    host: directory,
    sslmode: "disable",
    default_query_exec_mode: "simple_protocol",
  });
  const child = spawn(
    "go",
    [
      "test",
      "-race",
      "-count=1",
      "-p=1",
      "-timeout=60s",
      "./internal/pgledger",
      "./internal/gatewayruntime",
    ],
    {
      stdio: "inherit",
      env: {
        ...process.env,
        PGLEDGER_TEST_URL: `postgresql://postgres:postgres@/postgres?${params}`,
        PGLEDGER_TEST_DISPOSABLE: "1",
        PGLEDGER_TEST_SERIAL: "1",
      },
    },
  );
  const exitCode = await new Promise((resolve, reject) => {
    child.once("error", reject);
    child.once("exit", (code) => resolve(code ?? 1));
  });
  if (exitCode !== 0)
    throw new Error(`PostgreSQL settlement tests failed: ${exitCode}`);
  const ajv = new Ajv2020();
  addFormats(ajv);
  const valid = ajv.compile(
    JSON.parse(await readFile("schema/settlement-event.schema.json", "utf8")),
  );
  const events = await db.query("SELECT payload FROM neurogateway.outbox");
  if (events.rows.length === 0)
    throw new Error("settlement test produced no events");
  for (const { payload } of events.rows) {
    if (!valid(payload)) throw new Error(JSON.stringify(valid.errors));
  }
  console.log(
    `PASS ${events.rows.length} actual outbox payloads match usage.captured.v1`,
  );
} finally {
  await server.stop();
  await db.close();
  await rm(directory, { recursive: true, force: true });
}
