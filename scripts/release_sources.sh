#!/usr/bin/env bash
# Called by each GitHub Actions runner from the checkout used for the binary.
set -euo pipefail

platform="$1"
version="$2"
openssl="$3"
repo="$GITHUB_SERVER_URL/$GITHUB_REPOSITORY"
archive="whatscli_${version}_source"
go_version="$(go env GOVERSION)"
commit="$(git rev-parse HEAD)"

test "$commit" = "$GITHUB_SHA"
test -s LICENSE
test -s THIRD_PARTY_NOTICES.md
mkdir -p dist

# The native library comes from a different package on each runner. Retain
# the distribution revision, not just the upstream libcrypto version.
case "$platform" in
    linux_*)
        url="https://launchpad.net/ubuntu/+archive/primary/+sourcefiles/openssl/$openssl"
        native="[Ubuntu $openssl]($url/openssl_$openssl.dsc) · [Código original]($url/openssl_${openssl%%-*}.orig.tar.gz) · [Parches]($url/openssl_$openssl.debian.tar.xz)"
        ;;
    darwin_*)
        native="[OpenSSL $openssl](https://github.com/openssl/openssl/releases/download/openssl-$openssl/openssl-$openssl.tar.gz)"
        ;;
    windows_*)
        native="[MSYS2 UCRT64 $openssl](https://repo.msys2.org/mingw/sources/mingw-w64-openssl-$openssl.src.tar.zst)"
        ;;
    *) exit 1 ;;
esac
test -n "$openssl"
cat > "dist/$platform.sources.md" <<EOF
## $platform

[Fuentes de WhatsCLI $version]($repo/releases/download/v$version/$archive.tar.gz) · [Commit]($repo/tree/$commit) · [$go_version](https://go.dev/dl/$go_version.src.tar.gz)

Fuentes de OpenSSL para esta compilación · $native

EOF

# Only one job produces the portable source tree. Never package the working
# directory, local profiles, the build cache or credentials from checkout.
if [[ "$platform" == linux_amd64 ]]; then
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    root="$tmp/$archive"
    mkdir "$root"
    git archive "$commit" | tar -xf - -C "$root"
    (
        cd "$root"
        export GOWORK=off
        go mod vendor
        python3 -B scripts/notices.py --check --vendor vendor
        GOPROXY=off go build -mod=vendor -trimpath -o /dev/null ./cmd/whatscli
    )
    tar --sort=name --owner=0 --group=0 --numeric-owner --mtime="@$(git log -1 --format=%ct)" \
        -C "$tmp" -czf "dist/$archive.tar.gz" "$archive"
    cp LICENSE THIRD_PARTY_NOTICES.md dist/
fi
