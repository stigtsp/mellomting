#!/usr/bin/env bash
# Development deploy: build the Debian package (make deb) for the
# architectures a hosts file names, copy it to each host and install it
# with apt-get. postinst restarts a running service on an upgrade.
#
#   scripts/make_deploy_deb.sh HOSTS_FILE
#
# HOSTS_FILE has one host a line, an ssh destination and its Debian
# architecture; # starts a comment:
#
#   gpu1.lan        amd64
#   admin@spark-1   arm64
#
# Every make, ssh and scp command is printed before it runs. Each host
# runs sudo, over ssh -t so it can ask for a password. Hosts
# are done one at a time; a failed host is reported and the rest go on.
#
# The install passes --reinstall, as a rebuilt dirty tree keeps its
# version, and --allow-downgrades, for an older checkout.
set -euo pipefail

usage() {
	echo "usage: $0 HOSTS_FILE" >&2
	exit 2
}
[ $# -eq 1 ] || usage
hosts_file=$1
[ -r "$hosts_file" ] || { echo "$hosts_file: not readable" >&2; exit 2; }

cd "$(dirname "$0")/.."

# Read the whole file first: ssh in the loop below would eat its lines
# from stdin.
hosts=()
arches=()
n=0
while read -r host arch rest || [ -n "${host:-}" ]; do
	n=$((n + 1))
	case $host in '' | '#'*) continue ;; esac
	case $arch in
	amd64 | arm64) ;;
	*) echo "$hosts_file:$n: want 'HOST amd64|arm64', got '$host ${arch:-}'" >&2; exit 2 ;;
	esac
	case $rest in '' | '#'*) ;; *) echo "$hosts_file:$n: unexpected '$rest'" >&2; exit 2 ;; esac
	hosts+=("$host")
	arches+=("$arch")
done <"$hosts_file"
[ ${#hosts[@]} -gt 0 ] || { echo "$hosts_file: no hosts" >&2; exit 2; }

# run prints a command to stderr, single-quoting the words that need
# it, then runs it.
run() {
	local line=+ a q="'"
	for a in "$@"; do
		case $a in
		*[!A-Za-z0-9_@%+=:,./-]* | '') a="'${a//$q/$q\\$q$q}'" ;;
		esac
		line+=" $a"
	done
	echo "$line" >&2
	"$@"
}

need=$(printf '%s\n' "${arches[@]}" | sort -u | tr '\n' ' ')
run make deb DEB_ARCHES="$need"
debv=$(make -s --no-print-directory deb-version)

failed=()
for i in "${!hosts[@]}"; do
	host=${hosts[$i]}
	deb=mellomting_${debv}_${arches[$i]}.deb
	echo "==> $host: $deb"
	# The path goes unquoted into the remote command below.
	if dir=$(run ssh "$host" 'mktemp -d') && [[ $dir =~ ^/[A-Za-z0-9._/-]+$ ]] &&
		run scp "dist/$deb" "$host:$dir/" &&
		run ssh -t "$host" "sudo apt-get install -y --reinstall --allow-downgrades $dir/$deb; rc=\$?; rm -rf $dir; exit \$rc"; then
		echo "==> $host: installed $debv"
	else
		echo "==> $host: FAILED" >&2
		failed+=("$host")
	fi
done

if [ ${#failed[@]} -gt 0 ]; then
	echo "failed: ${failed[*]}" >&2
	exit 1
fi
