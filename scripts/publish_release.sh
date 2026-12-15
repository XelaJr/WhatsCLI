#!/usr/bin/env bash
# Called only by the final job, after all five native builds have passed.
set -euo pipefail

tag="v${VERSION:?}"
ref="refs/tags/$tag"
test "$GITHUB_EVENT_NAME" = push
test "$GITHUB_REF" = refs/heads/main || test "$GITHUB_REF" = "$ref"
test "$(git rev-parse HEAD)" = "$GITHUB_SHA"
(cd dist && sha256sum --strict --check checksums.txt)

# Create only an absent tag. GITHUB_TOKEN pushes do not launch another run.
if git show-ref --verify --quiet "$ref"; then
    test "$(git rev-parse "$ref^{commit}")" = "$GITHUB_SHA"
else
    test "$GITHUB_REF" = refs/heads/main
    git push origin "$GITHUB_SHA:$ref"
fi

repo="${GITHUB_REPOSITORY:?}"
base="$GITHUB_SERVER_URL/$repo/releases/download/$tag"
notes="${RUNNER_TEMP:?}/release-notes.md"
{
    if [[ -f ".github/releases/$tag.md" ]]; then
        cat ".github/releases/$tag.md"
        echo
    fi
    echo "[Instalación y actualización]($GITHUB_SERVER_URL/$repo/blob/$tag/README.md#instalación-rápida) · [SHA-256]($base/checksums.txt)"
    echo
    echo "[GPL-3.0-only]($base/LICENSE) · [Avisos de terceros]($base/THIRD_PARTY_NOTICES.md) · [Código fuente y módulos de Go]($base/whatscli_${VERSION}_source.tar.gz) · [Fuentes por plataforma]($base/SOURCES.md)"
} > "$notes"

flags=()
if [[ "$tag" == *-* ]]; then
    flags+=(--prerelease)
elif [[ "$GITHUB_REF" == refs/heads/main ]]; then
    flags+=(--latest)
fi

# Never overwrite a published binary. A partial upload can be resumed from
# the draft that gh release create leaves behind on a failed upload.
if draft=$(gh release view "$tag" --repo "$repo" --json isDraft --jq .isDraft 2>/dev/null); then
    if [[ "$draft" == false ]]; then
        echo "$tag is already published."
        exit 0
    fi
    test "$draft" = true
    gh release upload "$tag" dist/* --repo "$repo" --clobber
    gh release edit "$tag" --repo "$repo" --draft=false "${flags[@]}"
else
    gh release create "$tag" dist/* --repo "$repo" --verify-tag \
        --title "WhatsCLI $tag" --notes-file "$notes" --generate-notes "${flags[@]}"
fi
