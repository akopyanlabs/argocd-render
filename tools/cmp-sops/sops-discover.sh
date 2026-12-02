#!/bin/sh
# ArgoCD CMP discovery for the sops plugin: print matched paths when the
# application source (or its chart) carries SOPS content. Zero output = the
# plugin does not support this repository. cwd = application source directory.
#
# NOTE: match on NON-EMPTY OUTPUT, not on the command's exit code — find
# exits 0 even when nothing matches.
#
# 1) app layer: files with a top-level sops: marker
match=$(find . -maxdepth 1 -type f \( -name '*.yaml' -o -name '*.yml' \) \
    -exec grep -q '^sops:' {} \; -print)
[ -n "$match" ] && {
    printf '%s\n' "$match"
    exit 0
}

# 2) chart layer: app.yaml chartName -> charts/<chart>/secrets*
chart=$(yq -r '.chartName // ""' app.yaml 2>/dev/null)
[ -n "$chart" ] || exit 0
d=$PWD
while [ "$d" != / ] && [ ! -d "$d/charts" ]; do
    d=$(dirname "$d")
done
find "$d/charts/$chart" -maxdepth 1 -type f \
    \( -name 'secrets*.yaml' -o -name 'secrets*.yml' \) -print
