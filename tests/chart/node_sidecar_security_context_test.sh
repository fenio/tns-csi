#!/bin/bash
# Chart tests for the node sidecars' securityContext.
# Run: bash tests/chart/node_sidecar_security_context_test.sh
#
# The registrar and the liveness probe run non-root and the plugin is told which
# group to share its socket with. Without a runAsGroup nothing is shared, so the
# registrar has to keep the root-owned plugins_registry.

set -u

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHART="${SCRIPT_DIR}/../../charts/tns-csi-driver"
TMPDIR_ROOT="$(mktemp -d)"
trap 'rm -rf "${TMPDIR_ROOT}"' EXIT

failures=0

pass() { echo "PASS: $1"; }
fail() {
    echo "FAIL: $1"
    failures=$((failures + 1))
}

# render <chart dir> [helm args...]
render() {
    local chart=$1
    shift
    helm template sc-test "${chart}" \
        --show-only templates/node.yaml \
        --set truenas.url=wss://truenas.example/api/current \
        --set truenas.apiKey=test \
        --set 'storageClasses[0].server=truenas.example' \
        "$@"
}

# container <rendered> <name> -> that container's block.
container() {
    awk -v name="        - name: $2" '
        $0 == name { in_block = 1; print; next }
        in_block && (/^        - name: / || /^      [a-z]/) { exit }
        in_block { print }' <<<"$1"
}

# expect <description> <text> <line>...
expect() {
    local description=$1 text=$2 line
    shift 2
    for line in "$@"; do
        if grep -q -F -- "${line}" <<<"${text}"; then
            pass "${description}: ${line}"
        else
            fail "${description} is missing ${line}"
        fi
    done
}

# expect_root_sidecars <description> <rendered>
expect_root_sidecars() {
    if grep -q -E 'runAsUser|sidecar-gid|plugins_registry/' <<<"$2"; then
        fail "$1 still changes the sidecars"
    else
        pass "$1 leaves the sidecars as root"
    fi
    expect "$1" "$2" 'path: /var/lib/kubelet/plugins_registry'
}

if ! rendered=$(render "${CHART}" 2>&1); then
    fail "node plugin renders with defaults (helm template failed)"
    printf '    %s\n' "${rendered}"
else
    for name in csi-node-driver-registrar liveness-probe; do
        expect "${name}" "$(container "${rendered}" "${name}")" \
            'runAsNonRoot: true' 'runAsUser: 65532' 'runAsGroup: 65532' \
            'allowPrivilegeEscalation: false' 'readOnlyRootFilesystem: true' '- ALL' 'type: RuntimeDefault'
    done
    plugin=$(container "${rendered}" tns-csi-plugin)
    expect "plugin" "${plugin}" 'privileged: true' '"--sidecar-gid=65532"' \
        '"--registration-dir=/registration"' 'mountPath: /registration'
    if grep -q 'runAsNonRoot' <<<"${plugin}"; then
        fail "plugin picked up the sidecars' securityContext"
    fi
    expect "registration-dir" "${rendered}" 'path: /var/lib/kubelet/plugins_registry/tns.csi.io'
fi

# A large ID must not come out in scientific notation.
expect "large runAsGroup" "$(render "${CHART}" --set node.sidecarSecurityContext.runAsGroup=1000660000 2>&1)" '"--sidecar-gid=1000660000"'

expect_root_sidecars "a null context" "$(render "${CHART}" --set node.sidecarSecurityContext=null 2>&1)"

# --reuse-values from a release older than this setting.
old_values_chart="${TMPDIR_ROOT}/old-values"
cp -r "${CHART}" "${old_values_chart}"
awk '/^  sidecarSecurityContext:$/ { skip = 1; next }
     skip && /^    / { next }
     { skip = 0; print }' "${CHART}/values.yaml" >"${old_values_chart}/values.yaml"
if grep -q '^  sidecarSecurityContext:' "${old_values_chart}/values.yaml"; then
    fail "test setup did not remove node.sidecarSecurityContext"
elif ! out=$(render "${old_values_chart}" 2>&1); then
    fail "values without node.sidecarSecurityContext fail to render"
    printf '    %s\n' "${out}"
else
    expect_root_sidecars "values without the context" "${out}"
fi

if [ "${failures}" -ne 0 ]; then
    echo "${failures} chart test(s) failed"
    exit 1
fi
echo "all node sidecar securityContext chart tests passed"
