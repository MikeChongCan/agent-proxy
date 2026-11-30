#!/bin/sh
# herdr action: start a proxied session (agent = $1, default: login shell)
# and open it in a new herdr tab.
AP="${AGENTPROXY_BIN:-fleet-central}"
[ -f "$HERDR_PLUGIN_CONFIG_DIR/.env" ] && . "$HERDR_PLUGIN_CONFIG_DIR/.env"
"$AP" serve --daemon --mirror "${AGENTPROXY_MIRROR:-herdr}" $AGENTPROXY_SERVE_ARGS || exit 1
if [ $# -eq 0 ]; then set -- "${SHELL:-/bin/sh}" -l; fi
exec "$AP" spawn --mirror herdr --origin herdr-plugin --cwd-from-herdr -- "$@" >/dev/null
