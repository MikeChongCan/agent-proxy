#!/bin/sh
# herdr [[startup]] hook: start the fleet-central daemon if it isn't running.
# Extra daemon flags (e.g. --rex ws://127.0.0.1:9000/agents) go in
#   $(herdr plugin config-dir agentproxy)/.env  as  AGENTPROXY_SERVE_ARGS="..."
AP="${AGENTPROXY_BIN:-fleet-central}"
[ -f "$HERDR_PLUGIN_CONFIG_DIR/.env" ] && . "$HERDR_PLUGIN_CONFIG_DIR/.env"
# shellcheck disable=SC2086
exec "$AP" serve --daemon --mirror "${AGENTPROXY_MIRROR:-herdr}" $AGENTPROXY_SERVE_ARGS
