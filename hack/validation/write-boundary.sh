#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C

# Write Boundary Validation
#
# SCOPE.md lists every resource Karpenter's core RBAC allows it to change, under
# "Current Write Permissions". This script fails when that table and the chart's
# write rules disagree, so widening (or narrowing) Karpenter's write permissions
# has to update the documented scope in the same change.

SCOPE_FILE="${SCOPE_FILE:-SCOPE.md}"
RBAC_FILES=(${RBAC_FILES:-kwok/charts/templates/clusterrole.yaml kwok/charts/templates/role.yaml})

# Prints "<group>/<resource> <verb>" for every write verb granted by the RBAC files.
# The core API group ("") is written as "core".
rbac_writes() {
  awk '
    function list(line,   s) {
      s = line
      sub(/^[^[]*\[/, "", s); sub(/\].*$/, "", s)
      gsub(/[" ]/, "", s)
      return s
    }
    /^[ \t]*-[ \t]*apiGroups:/ { groups = list($0); resources = ""; next }
    /^[ \t]*resources:/              { resources = list($0); next }
    /^[ \t]*verbs:/ {
      ng = split(groups, g, ","); if (ng == 0) { ng = 1; g[1] = "" } nr = split(resources, r, ","); nv = split(list($0), v, ",")
      for (i = 1; i <= ng; i++) for (j = 1; j <= nr; j++) for (k = 1; k <= nv; k++) {
        if (v[k] ~ /^(create|update|patch|delete|deletecollection|\*)$/) {
          grp = (g[i] == "") ? "core" : g[i]
          print grp "/" r[j], v[k]
        }
      }
    }
  ' "${RBAC_FILES[@]}" | sort -u
}

# Prints "<group>/<resource> <verb>" for every row of the "Current Write Permissions" table.
documented_writes() {
  awk '
    /^#+ Current Write Permissions/ { in_section = 1; next }
    in_section && /^#/              { in_section = 0 }
    in_section && /^\| `/ {
      n = split($0, cell, "|")
      res = cell[2]; gsub(/[` ]/, "", res)
      nv = split(cell[3], v, ",")
      for (k = 1; k <= nv; k++) { gsub(/ /, "", v[k]); if (v[k] != "") print res, v[k] }
    }
  ' "${SCOPE_FILE}" | sort -u
}

actual="$(rbac_writes)"
documented="$(documented_writes)"

if [[ -z "${documented}" ]]; then
  echo "write-boundary: no \"Current Write Permissions\" table found in ${SCOPE_FILE}" >&2
  exit 1
fi

undocumented="$(comm -23 <(echo "${actual}") <(echo "${documented}"))"
stale="$(comm -13 <(echo "${actual}") <(echo "${documented}"))"

if [[ -n "${undocumented}" || -n "${stale}" ]]; then
  echo "write-boundary: Karpenter's write permissions and ${SCOPE_FILE} disagree." >&2
  if [[ -n "${undocumented}" ]]; then
    echo "  Granted in RBAC but not listed in ${SCOPE_FILE} (a scope change, see \"Write Boundary\"):" >&2
    echo "${undocumented}" | sed 's/^/    /' >&2
  fi
  if [[ -n "${stale}" ]]; then
    echo "  Listed in ${SCOPE_FILE} but no longer granted in RBAC:" >&2
    echo "${stale}" | sed 's/^/    /' >&2
  fi
  exit 1
fi
