// Cloudflare Workers: `wrangler deploy` (see wrangler.toml.example).
import { relay } from "./relay.mjs";

export default {
  fetch(request, env) {
    return relay(request, env);
  },
};
