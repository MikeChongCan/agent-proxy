#!/bin/sh
# herdr popup pane: pick an existing proxied session and open it in a herdr tab.
exec "${AGENTPROXY_BIN:-fleet-central}" pick --herdr
