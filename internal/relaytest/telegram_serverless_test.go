package relaytest

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The tgcloud CLI deploys every .js file under tgcloud/ and refuses a project
// that keeps its modules in the project root. The built folder must have that
// layout, without the example settings among the deployed modules.
func TestTelegramServerlessTemplateHasTheCurrentLayout(t *testing.T) {
	root := filepath.Join(buildRelays(t), "telegram-serverless")
	var files []string
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(root, path)
		files = append(files, filepath.ToSlash(name))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want := "config.example.js tgcloud/handlers/callback_query.js tgcloud/handlers/message.js tgcloud/lib/forward.js tgcloud/tasks/retryUpdate.js"
	if got := strings.Join(files, " "); got != want {
		t.Fatalf("built files:\n%s\nwant:\n%s", got, want)
	}
}

// The template runs without what Telegram's runtime lacks (URL, timers), only
// uses a port it can reach, and hands an update the worker did not take to a
// task, because the platform repeats nothing itself.
func TestTelegramServerlessTemplateRetriesThroughTasks(t *testing.T) {
	dist := buildRelays(t)
	script := `
import { mkdirSync, writeFileSync, existsSync } from "node:fs";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
const root = process.argv[1];
const load = async (name) => (await import(pathToFileURL(join(root, "tgcloud", name + ".js")).href)).default;
mkdirSync(join(root, "node_modules", "sdk"), { recursive: true });
writeFileSync(join(root, "node_modules", "sdk", "package.json"), '{"name":"sdk","type":"module","main":"index.js"}');
writeFileSync(join(root, "node_modules", "sdk", "index.js"), "export const { fetch, tasks } = globalThis.telegramSDK;\n");
writeFileSync(join(root, "tgcloud", "lib", "config.js"), 'export const WORKER_URL = "https://worker.example/", WEBHOOK_SECRET = "w", WORKER_SECRET = "s";\n');
const accepted = { "x-oasa-telegram-accepted": "1" };
let answers = [], requests = [], queue = [];
globalThis.telegramSDK = {
  fetch: async (address, init) => {
    requests.push(address + " " + init.method + " " + init.headers.authorization + " " + init.body);
    const [status, headers = {}] = answers.shift() ?? [503];
    if (!status) throw new TypeError("fetch failed");
    return { status, headers: { get: (name) => headers[name] ?? null } };
  },
  tasks: { enqueue: async (name, input, { delay }) => {
    if (!existsSync(join(root, "tgcloud", "tasks", name + ".js"))) throw new Error("TASK_NOT_FOUND");
    queue.push({ name, input: JSON.parse(JSON.stringify(input)), delay });
  } },
};
console.warn = () => {};
const message = await load("handlers/message"), callback = await load("handlers/callback_query"), retry = await load("tasks/retryUpdate");
for (const name of ["URL", "setTimeout", "setInterval", "setImmediate", "AbortSignal", "fetch"]) delete globalThis[name];
const check = (what, got, want) => {
  if (JSON.stringify(got) !== JSON.stringify(want)) console.log(what + ": " + JSON.stringify(got) + ", want " + JSON.stringify(want));
};
const update = { update_id: 7, message: { text: "/stations" } };
const request = "https://worker.example/internal/telegram/enqueue POST Bearer s " + JSON.stringify(update);

answers = [[200, accepted]];
await message(update.message, { update });
check("accepted", [requests, queue], [[request], []]);

// The request was refused, for example while a secret is being changed: the
// update is not queued yet and must not be lost.
for (const status of [400, 403]) {
  answers = [[status]]; requests = []; queue = [];
  await callback({}, { update });
  check("refused " + status, [requests, queue], [[request], [{ name: "retryUpdate", input: { update, retries: 1 }, delay: 10 }]]);
}

// Not reachable, then an answer that is not the worker's, then queued.
answers = [[0], [200], [200, accepted]]; requests = []; queue = [];
await message(update.message, { update });
check("first retry", queue, [{ name: "retryUpdate", input: { update, retries: 1 }, delay: 10 }]);
await retry(queue.shift().input, {});
check("second retry", queue, [{ name: "retryUpdate", input: { update, retries: 2 }, delay: 30 }]);
await retry(queue.shift().input, {});
check("delivered", [requests, queue], [[request, request, request], []]);

// The worker stays away: the chain ends after about an hour, with an error.
answers = []; requests = []; queue = [];
let waited = 0, failure = "";
await message(update.message, { update });
while (queue.length && requests.length < 100) {
  const task = queue.shift();
  waited += task.delay;
  await retry(task.input, {}).catch((error) => { failure = error.message; });
}
check("given up", [waited >= 1800 && waited <= 7200, requests.length < 100, failure], [true, true, "the OASA worker answered 503"]);
console.log("done");`
	cmd := exec.Command("node", "--input-type=module", "-e", script, filepath.Join(dist, "telegram-serverless"))
	cmd.Env = append(os.Environ(), "NODE_NO_WARNINGS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v %s", err, out)
	}
	if string(out) != "done\n" {
		t.Errorf("%s", out)
	}
}
