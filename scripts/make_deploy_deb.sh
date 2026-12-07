#!/usr/bin/env bash
# Development deploy: build the Debian package (make deb) for the
# architectures a hosts file names, and install it on each host with
# one ssh command as root: the package goes over ssh's stdin into a
# temporary file that is checked against the local SHA-256, then
# installed with apt-get. postinst restarts a running service on an
# upgrade.
#
#   scripts/make_deploy_deb.sh HOSTS_FILE
#
# HOSTS_FILE has one host a line, an ssh destination and its Debian
# architecture; # starts a comment:
#
#   root@gpu1.lan    amd64
#   root@spark-1     arm64
#
# The make and ssh commands are printed before they run. Hosts are done
# one at a time; a failed host is reported and the rest go on.
#
# The install passes --reinstall, as a rebuilt dirty tree keeps its
# version, and --allow-downgrades, for an older checkout. With no
# terminal to ask on, dpkg keeps a locally edited config file.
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

# show prints a command to stderr, single-quoting the words that need
# it, so the line can be pasted back into a shell.
show() {
	local line=+ a q="'"
	for a in "$@"; do
		case $a in
		'<') ;; # a redirection, not a word
		*[!A-Za-z0-9_@%+=:,./-]* | '') a="'${a//$q/$q\\$q$q}'" ;;
		esac
		line+=" $a"
	done
	echo "$line" >&2
}

# install is run on each host, the package on its stdin and its
# SHA-256 in $sum, set before it. The .deb suffix is what makes apt-get
# read the argument as a file.
install='f=$(mktemp --suffix=.deb) || exit
cat >"$f" &&
echo "$sum  $f" | sha256sum -c --quiet &&
DEBIAN_FRONTEND=noninteractive apt-get install -y --reinstall --allow-downgrades \
	-o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold "$f"
rc=$?
rm -f "$f"
exit $rc'


sha256() {
	if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1
}

need=$(printf '%s\n' "${arches[@]}" | sort -u | tr '\n' ' ')
show make deb DEB_ARCHES="$need"
make deb DEB_ARCHES="$need"
debv=$(make -s --no-print-directory deb-version)

failed=()
for i in "${!hosts[@]}"; do
	host=${hosts[$i]}
	deb=mellomting_${debv}_${arches[$i]}.deb
	echo "==> $host: $deb"
	sum=$(sha256 "dist/$deb")
	[[ $sum =~ ^[0-9a-f]{64}$ ]] || { echo "dist/$deb: no SHA-256" >&2; exit 1; }
	show ssh "$host" "sum=$sum; $install" "<" "dist/$deb"
	if ssh "$host" "sum=$sum; $install" <"dist/$deb"; then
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
