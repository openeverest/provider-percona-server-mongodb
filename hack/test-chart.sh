#!/usr/bin/env bash
# Copyright (C) 2026 The OpenEverest Contributors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Renders the chart and checks that the Provider names the default preset of
# each topology in spec.topologies.<topology>.defaultPreset, that the name is
# that of a rendered ClusterInstancePreset, and that it follows default: true
# in the values. The chart's dependencies must be built (helm dependency
# build). Usage: hack/test-chart.sh [chart-dir]

set -euo pipefail

CHART_DIR=${1:-charts/provider-percona-server-mongodb}
HELM=${HELM:-helm}
YQ=${YQ:-yq}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

failures=0
fail() {
	echo "FAIL: $*" >&2
	failures=$((failures + 1))
}

# render <name> <yq expression applied to values.yaml> renders the chart
# with the edited values into $work/<name>.yaml, and its error into
# $work/<name>.err.
render() {
	"$YQ" "$2" "$CHART_DIR/values.yaml" >"$work/$1.values.yaml"
	"$HELM" template test "$CHART_DIR" -f "$work/$1.values.yaml" \
		>"$work/$1.yaml" 2>"$work/$1.err"
}

# expect_defaults <name> <topology=preset ...> checks the default preset the
# rendered Provider names for every topology it has; an empty preset means
# none.
expect_defaults() {
	local name=$1 want got rendered topology preset
	shift
	want=$(printf '%s\n' "$@" | sort)
	got=$("$YQ" -N 'select(.kind == "Provider") | .spec.topologies | to_entries | .[] | .key + "=" + (.value.defaultPreset // "")' \
		"$work/$name.yaml" | sort)
	if [ "$got" != "$want" ]; then
		fail "$name: Provider default presets are"$'\n'"$got"$'\n'"want"$'\n'"$want"
	fi
	rendered=$("$YQ" -N 'select(.kind == "ClusterInstancePreset") | .metadata.name + "=" + .spec.topology.type' \
		"$work/$name.yaml")
	for pair in "$@"; do
		topology=${pair%%=*}
		preset=${pair#*=}
		[ -z "$preset" ] && continue
		if ! grep -qx "$preset=$topology" <<<"$rendered"; then
			fail "$name: no ClusterInstancePreset $preset for topology $topology is rendered"
		fi
	done
}

# expect_failure <name> <message> checks the chart refused to render, naming
# message.
expect_failure() {
	if grep -qF "$2" "$work/$1.err"; then
		return
	fi
	fail "$1: want a render error containing \"$2\", got: $(cat "$work/$1.err")"
}

if render defaults '.'; then
	expect_defaults defaults replicaSet=psmdb-replicaset sharded=psmdb-sharded
else
	fail "defaults: $(cat "$work/defaults.err")"
fi

# Moving default: true to another preset of the topology moves the Provider's
# default with it.
if render moved '.presets[0].default = false |
	.presets += [.presets[0] | .name = "replicaset-large" | .default = true]'; then
	expect_defaults moved replicaSet=psmdb-replicaset-large sharded=psmdb-sharded
else
	fail "moved: $(cat "$work/moved.err")"
fi

# A disabled preset is no default, so the topology has none.
if render disabled '.presets[1].enabled = false'; then
	expect_defaults disabled replicaSet=psmdb-replicaset sharded=
else
	fail "disabled: $(cat "$work/disabled.err")"
fi

if render no-default '.presets[].default = false'; then
	expect_defaults no-default replicaSet= sharded=
else
	fail "no-default: $(cat "$work/no-default.err")"
fi

if render two-defaults '.presets += [.presets[0] | .name = "replicaset-large"]'; then
	fail "two-defaults: rendered with two default presets for replicaSet"
else
	expect_failure two-defaults 'presets replicaset and replicaset-large are both the default for topology "replicaSet"'
fi

if render unknown-topology '.presets[0].spec.topology.type = "standalone"'; then
	fail "unknown-topology: rendered a default preset for a topology the provider does not have"
else
	expect_failure unknown-topology 'preset psmdb-replicaset is the default for topology "standalone", which the provider does not have'
fi

if render no-topology 'del(.presets[0].spec.topology)'; then
	fail "no-topology: rendered a default preset without spec.topology.type"
else
	expect_failure no-topology 'preset replicaset is a default preset but sets no spec.topology.type'
fi

if [ "$failures" -gt 0 ]; then
	echo "$failures chart check(s) failed" >&2
	exit 1
fi
echo "Chart checks passed."
