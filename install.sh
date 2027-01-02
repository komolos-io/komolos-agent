#!/bin/sh
# Install komolos-agent on Linux, macOS, or Windows from Git Bash.
#
#   curl -fsSL https://raw.githubusercontent.com/komolos-io/komolos-agent/main/install.sh | sh
#
# Pin a version:     ... | KOMOLOS_VERSION=v0.1.0 sh
# Choose the folder: ... | KOMOLOS_INSTALL_DIR=/opt/komolos/bin sh
# Use a mirror:      ... | KOMOLOS_DOWNLOAD_BASE=https://downloads.example.com/v0.1.0 sh
#
# What it does: detects your OS and CPU, downloads the matching archive from
# the GitHub Release, checks its SHA-256 against the release's checksums.txt,
# verifies the checksums file's signature if cosign is installed, and installs
# one binary. It installs nothing if any check fails. Without root it installs
# to ~/.local/bin; as root, to /usr/local/bin. It never asks for sudo.
#
# In Git Bash, MSYS2 or Cygwin on Windows it runs the Windows installer
# (install.ps1), which makes the same checks and sets the Windows PATH.
#
# Everything runs inside main(), called on the last line, so a partly
# downloaded copy of this script does nothing.

set -eu

REPO="komolos-io/komolos-agent"
BIN="komolos-agent"

# Colour only on an interactive terminal, and never with NO_COLOR set.
# A status is the terminal's own mark: a shape on a tinted cell, so it reads
# without colour too. 24-bit colour where the terminal says it has it.
if [ -t 2 ] && [ -z "${NO_COLOR:-}" ] && [ "${TERM:-}" != dumb ]; then
	case "${COLORTERM:-}" in
	truecolor | 24bit)
		C_OK=$(printf '\033[38;2;163;190;140;1m') C_BAD=$(printf '\033[38;2;224;134;142;1m') C_SKIP=$(printf '\033[38;2;141;151;170m')
		T_OK=$(printf '\033[48;2;54;63;59m') T_BAD=$(printf '\033[48;2;66;52;60m') T_SKIP=$(printf '\033[48;2;38;43;52m')
		;;
	*)
		C_OK=$(printf '\033[38;5;108;1m') C_BAD=$(printf '\033[38;5;174;1m') C_SKIP=$(printf '\033[38;5;245m')
		T_OK=$(printf '\033[48;5;237m') T_BAD=$(printf '\033[48;5;237m') T_SKIP=$(printf '\033[48;5;236m')
		;;
	esac
	# A terminal that says its background is light gets the shapes without the tint.
	case "${COLORFGBG:-}" in *';7' | *';15') T_OK='' T_BAD='' T_SKIP='' ;; esac
	C_DIM=$(printf '\033[2m') C_AQUA=$(printf '\033[38;5;44m') C_OFF=$(printf '\033[0m')
else
	C_OK='' C_BAD='' C_SKIP='' T_OK='' T_BAD='' T_SKIP='' C_DIM='' C_AQUA='' C_OFF=''
fi
say() { printf '%s\n' "$*" >&2; }
# Passed, not checked, failed. Plain ASCII where the terminal is not UTF-8.
M_OK='+' M_SKIP='-' M_BAD='x'
case "${LC_ALL:-${LC_CTYPE:-${LANG:-}}}" in *UTF-8* | *utf-8* | *utf8*) M_OK='●' M_SKIP='○' M_BAD='■' ;; esac
chip() { # state: its mark, three cells wide
	case $1 in
	ok) printf '%s%s %s %s' "$T_OK" "$C_OK" "$M_OK" "$C_OFF" ;;
	skip) printf '%s%s %s %s' "$T_SKIP" "$C_SKIP" "$M_SKIP" "$C_OFF" ;;
	*) printf '%s%s %s %s' "$T_BAD" "$C_BAD" "$M_BAD" "$C_OFF" ;;
	esac
}
row() { # state label value
	printf ' %s %-14s%s%s%s\n' "$(chip "$1")" "$2" "$C_DIM" "$3" "$C_OFF" >&2
}
fail() {
	printf ' %s %skomolos install: %s%s\n' "$(chip bad)" "$C_BAD" "$*" "$C_OFF" >&2
	exit 1
}
banner() {
	[ -t 2 ] || return 0
	i=0
	printf '\n' >&2
	while IFS= read -r l; do
		shade=$(printf '23\n30\n37\n44\n51' | sed -n "$((i + 1))p")
		if [ -n "$C_OFF" ]; then printf '  \033[38;5;%s;1m%s\033[0m\n' "$shade" "$l" >&2; else printf '  %s\n' "$l" >&2; fi
		i=$((i + 1))
	done <<'ART'
    __ ______  __  _______  __    ____  _____
   / //_/ __ \/  |/  / __ \/ /   / __ \/ ___/
  / ,< / / / / /|_/ / / / / /   / / / /\__ \
 / /| / /_/ / /  / / /_/ / /___/ /_/ /___/ /
/_/ |_\____/_/  /_/\____/_____/\____//____/
ART
	printf '\n  %skomolos-agent installer%s\n\n' "$(printf '\033[1m')" "$C_OFF" >&2
}
have() { command -v "$1" >/dev/null 2>&1; }

# windows_install hands over to the Windows installer and exits with its
# result. Git Bash has no irm or iex, but it can start PowerShell, which does.
windows_install() {
	ps=''
	for p in powershell.exe pwsh.exe "${SYSTEMROOT:-C:/Windows}/System32/WindowsPowerShell/v1.0/powershell.exe"; do
		if have "$p"; then
			ps=$p
			break
		fi
	done
	[ -n "$ps" ] || fail "PowerShell was not found. Download the Windows zip from https://github.com/$REPO/releases/latest"
	url=${KOMOLOS_INSTALL_PS1:-https://raw.githubusercontent.com/$REPO/main/install.ps1}
	# PSModulePath from another PowerShell breaks this one. The two MSYS
	# settings keep Git Bash from rewriting the address as a file path. The
	# script itself may be arriving on standard input, so nothing else reads it.
	MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*' env -u PSModulePath "$ps" -NoProfile -ExecutionPolicy Bypass \
		-Command "\$ErrorActionPreference='Stop'; [Net.ServicePointManager]::SecurityProtocol='Tls12'; irm '$url' | iex" </dev/null ||
		fail "the Windows installer did not finish; nothing else was changed"
	say "  ${C_DIM}Next${C_OFF}  open a new Git Bash window, then run ${C_AQUA}$BIN${C_OFF}"
	say ""
	exit 0
}

detect_platform() {
	os=$(uname -s)
	case "$os" in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	MINGW* | MSYS* | CYGWIN*) windows_install ;;
	*) fail "unsupported OS: $os" ;;
	esac
	arch=$(uname -m)
	case "$arch" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) fail "unsupported CPU: $arch" ;;
	esac
	# Rosetta on Apple silicon reports x86_64; prefer the native build.
	if [ "$os" = darwin ] && [ "$arch" = amd64 ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || echo 0)" = 1 ]; then
		arch=arm64
	fi
}

fetch() { # url dest
	if have curl; then
		curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o "$2" "$1"
	elif have wget; then
		wget -q --https-only -O "$2" "$1"
	else
		fail "need curl or wget"
	fi
}

sha256_of() {
	if have sha256sum; then
		sha256sum "$1" | awk '{print $1}'
	elif have shasum; then
		shasum -a 256 "$1" | awk '{print $1}'
	elif have openssl; then
		openssl dgst -sha256 "$1" | awk '{print $NF}'
	else
		fail "need sha256sum, shasum or openssl to verify the download"
	fi
}

main() {
	detect_platform
	version=${KOMOLOS_VERSION:-latest}
	if [ -n "${KOMOLOS_DOWNLOAD_BASE:-}" ]; then # your own mirror of the release files
		base=${KOMOLOS_DOWNLOAD_BASE%/}
	elif [ "$version" = latest ]; then
		base="https://github.com/$REPO/releases/latest/download"
	else
		base="https://github.com/$REPO/releases/download/$version"
	fi
	archive="${BIN}_${os}_${arch}.tar.gz"

	tmp=$(mktemp -d 2>/dev/null || mktemp -d -t komolos)
	trap 'rm -rf "$tmp"' EXIT INT TERM

	banner
	fetch "$base/$archive" "$tmp/$archive" || fail "download failed: $base/$archive"
	fetch "$base/checksums.txt" "$tmp/checksums.txt" || fail "could not download checksums.txt"
	row ok Downloaded "$archive ($version)"

	if have cosign; then
		fetch "$base/checksums.txt.sigstore.json" "$tmp/checksums.txt.sigstore.json" ||
			fail "could not download the checksums signature"
		cosign verify-blob \
			--bundle "$tmp/checksums.txt.sigstore.json" \
			--certificate-oidc-issuer https://token.actions.githubusercontent.com \
			--certificate-identity-regexp "^https://github.com/$REPO/\.github/workflows/release\.yml@refs/tags/v" \
			"$tmp/checksums.txt" >/dev/null 2>&1 || fail "signature check FAILED for checksums.txt; nothing installed"
		row ok Signature "signed by the $REPO release workflow"
	else
		row skip Signature "not checked (install cosign to check it)"
	fi

	want=$(awk -v f="$archive" '$2 == f {print $1}' "$tmp/checksums.txt")
	[ -n "$want" ] || fail "$archive is not listed in checksums.txt"
	got=$(sha256_of "$tmp/$archive")
	[ "$want" = "$got" ] || fail "checksum mismatch for $archive (want $want, got $got); nothing installed"
	row ok Checksum "matches checksums.txt"

	tar -xzf "$tmp/$archive" -C "$tmp" "$BIN" || fail "could not unpack $archive"

	if [ -n "${KOMOLOS_INSTALL_DIR:-}" ]; then
		dir=$KOMOLOS_INSTALL_DIR
	elif [ "$(id -u)" = 0 ]; then
		dir=/usr/local/bin
	else
		dir="$HOME/.local/bin"
	fi
	mkdir -p "$dir"
	# Copy then rename, so a running copy is never half-overwritten.
	cp "$tmp/$BIN" "$dir/.$BIN.new"
	chmod 0755 "$dir/.$BIN.new"
	mv -f "$dir/.$BIN.new" "$dir/$BIN"

	row ok Installed "$dir/$BIN"
	say ""
	case ":$PATH:" in
	*":$dir:"*) ;;
	*) say "  ${C_DIM}Add to PATH${C_OFF}  export PATH=\"$dir:\$PATH\"" ;;
	esac
	say "  ${C_DIM}Try${C_OFF}  ${C_AQUA}$BIN --help${C_OFF}"
	say ""
}

main "$@"
