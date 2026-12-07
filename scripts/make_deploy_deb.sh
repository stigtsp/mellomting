#!/usr/bin/env bash
# Development deploy: build the Debian package for the architectures a
# hosts file names and install it on each host, one at a time.
#
#   scripts/make_deploy_deb.sh HOSTS_FILE
#
# HOSTS_FILE has one host a line, an ssh destination (root) and its
# Debian architecture; # starts a comment:
#
#   root@gpu1.lan    amd64
#   root@spark-1     arm64
set -euo pipefail

die() { echo "$*" >&2; exit 2; }

[ $# -eq 1 ] || die "usage: $0 HOSTS_FILE"
hosts_file=$1
[ -r "$hosts_file" ] || die "$hosts_file: not readable"
cd "$(dirname "$0")/.."

# Every line is checked before the build, so a typo costs nothing.
targets=()
n=0
while read -r line || [ -n "$line" ]; do
	n=$((n + 1))
	read -r host arch rest <<<"${line%%#*}"
	[ -n "$host" ] || continue
	[[ $arch =~ ^(amd64|arm64)$ && -z $rest ]] ||
		die "$hosts_file:$n: want 'SSH_DEST amd64|arm64', got '$line'"
	targets+=("$host $arch")
done <"$hosts_file"
[ ${#targets[@]} -gt 0 ] || die "$hosts_file: no hosts"

arches=$(printf '%s\n' "${targets[@]#* }" | sort -u | xargs)
echo "+ make deb DEB_ARCHES='$arches'" >&2
make deb DEB_ARCHES="$arches"
version=$(make -s --no-print-directory deb-version)

sha256() {
	if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1
}

# Run on the host with the package on stdin and its SHA-256 in $sum.
# apt-get reads its argument as a file only with the .deb suffix.
# No single quotes, so the printed command pastes back.
install='f=$(mktemp --suffix=.deb) && trap "rm -f $f" EXIT &&
cat >"$f" && echo "$sum  $f" | sha256sum -c --quiet &&
DEBIAN_FRONTEND=noninteractive apt-get install -y "$f"'

failed=()
for target in "${targets[@]}"; do
	host=${target% *}
	deb=dist/mellomting_${version}_${target#* }.deb
	remote="sum=$(sha256 "$deb"); $install"
	echo "+ ssh $host '$remote' <$deb" >&2
	if ssh "$host" "$remote" <"$deb"; then
		echo "==> $host: installed $version"
	else
		echo "==> $host: FAILED" >&2
		failed+=("$host")
	fi
done

[ ${#failed[@]} -eq 0 ] || { echo "failed: ${failed[*]}" >&2; exit 1; }
