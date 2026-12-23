package relaytest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Cloudflare's runtime (workerd) accepts redirect: "error" only from the
// compatibility date 2026-12-22 on; before that, fetch throws a TypeError
// before anything is sent. The shipped wrangler.toml.example uses an older
// date, so the relay must only use "follow" or "manual". A redirect answer of
// the worker must still not be followed or acknowledged.
func TestCloudflareRelayUsesARedirectModeWorkerdAccepts(t *testing.T) {
	for _, tool := range []string{"node", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dist := t.TempDir()
	if out, err := exec.Command("bash", "../../deploy/serverless/build.sh", dist).CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	script := `
const relay = (await import(process.argv[1])).default;
let sent = 0, answer;
globalThis.fetch = async (url, init = {}) => {
  const mode = init.redirect ?? "follow";
  if (mode !== "follow" && mode !== "manual")
    throw new TypeError('Invalid redirect value. Use "follow" or "manual".');
  sent++;
  if (answer.status >= 300 && answer.status < 400 && mode === "follow") throw new Error("the relay followed a redirect");
  return answer;
};
const secret = "` + webhookSecret + `";
const env = { OASA_TELEGRAM_SECRET: secret, OASA_TELEGRAM_WORKER_SECRET: "` + workerSecret + `", OASA_WORKER_URL: "https://worker.example" };
const call = async (response) => {
  answer = response;
  const request = new Request("https://relay.example/", { method: "POST", headers: { "x-telegram-bot-api-secret-token": secret }, body: '{"update_id":1}' });
  return (await relay.fetch(request, env)).status;
};
const queued = await call(new Response("", { status: 200, headers: { "x-oasa-telegram-accepted": "1" } }));
const redirected = await call(new Response("", { status: 302, headers: { location: "https://elsewhere.example/" } }));
console.log(queued, redirected, sent);`
	cmd := exec.Command("node", "--input-type=module", "-e", script, filepath.Join(dist, "cloudflare", "worker.mjs"))
	cmd.Env = append(os.Environ(), "NODE_NO_WARNINGS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "200 503 2" {
		t.Fatalf("queued update, redirecting worker, requests sent = %q, want \"200 503 2\"", got)
	}
}
