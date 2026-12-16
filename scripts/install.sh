#!/bin/sh
# Instalador oficial de WhatsCLI para Linux y macOS.
# Descarga el binario autocontenido desde GitHub Releases y verifica su SHA-256.
set -eu

REPO="${WHATSCLI_REPO:-XelaJr/WhatsCLI}"
VERSION_INPUT="${WHATSCLI_VERSION:-}"
INSTALL_DIR="${WHATSCLI_INSTALL_DIR:-${HOME}/.local/bin}"
BASE_URL="${WHATSCLI_BASE_URL:-}"
TOKEN="${GITHUB_TOKEN:-${GH_TOKEN:-}}"

TMP_DIR=""
TMP_BIN=""

say() {
	printf '%s\n' "$*"
}

die() {
	printf 'Error: %s\n' "$*" >&2
	exit 1
}

cleanup() {
	if [ -n "${TMP_BIN}" ] && [ -e "${TMP_BIN}" ]; then
		rm -f "${TMP_BIN}" 2>/dev/null || true
	fi
	if [ -n "${TMP_DIR}" ] && [ -d "${TMP_DIR}" ]; then
		rm -rf "${TMP_DIR}" 2>/dev/null || true
	fi
}

trap cleanup EXIT INT TERM

usage() {
	cat <<'EOF'
Uso: install.sh [--version vX.Y.Z] [--dir /ruta/bin] [--repo usuario/repo]

Variables de entorno admitidas:
  WHATSCLI_VERSION      Version concreta a instalar (por defecto: ultima release)
  WHATSCLI_INSTALL_DIR  Carpeta de destino (por defecto: $HOME/.local/bin)
  WHATSCLI_REPO         Repositorio de GitHub (por defecto: XelaJr/WhatsCLI)
  GITHUB_TOKEN          Token de GitHub (necesario solo si el repositorio es privado)
EOF
}

while [ "$#" -gt 0 ]; do
	case "$1" in
		--version)
			[ "$#" -ge 2 ] || die "Falta el valor para --version"
			VERSION_INPUT="$2"
			shift 2
			;;
		--dir)
			[ "$#" -ge 2 ] || die "Falta el valor para --dir"
			INSTALL_DIR="$2"
			shift 2
			;;
		--repo)
			[ "$#" -ge 2 ] || die "Falta el valor para --repo"
			REPO="$2"
			shift 2
			;;
		-h|--help)
			usage
			exit 0
			;;
		*)
			die "Opcion no reconocida: $1 (usa --help para ver las opciones)"
			;;
	esac
done

need_cmd() {
	command -v "$1" >/dev/null 2>&1 || die "Se necesita '$1' para completar la instalacion."
}

detect_os() {
	uname_s="$(uname -s 2>/dev/null || true)"
	case "$uname_s" in
		Linux)  printf 'linux' ;;
		Darwin) printf 'darwin' ;;
		*)      die "Sistema operativo no compatible: ${uname_s}. Este script soporta Linux y macOS." ;;
	esac
}

detect_arch() {
	os_name="$1"
	uname_m="$(uname -m 2>/dev/null || true)"
	case "$uname_m" in
		x86_64|amd64)
			if [ "$os_name" = "darwin" ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || echo 0)" = "1" ]; then
				printf 'arm64'
			else
				printf 'amd64'
			fi
			;;
		aarch64|arm64)
			printf 'arm64'
			;;
		*)
			die "Arquitectura no compatible: ${uname_m}. Se admiten amd64 (x86_64) y arm64 (aarch64)."
			;;
	esac
}

choose_downloader() {
	if command -v curl >/dev/null 2>&1; then
		printf 'curl'
	elif command -v wget >/dev/null 2>&1; then
		printf 'wget'
	else
		die "Se necesita 'curl' o 'wget' para descargar WhatsCLI."
	fi
}

download_public() {
	url="$1"
	dest="$2"
	if [ "$DOWNLOADER" = "curl" ]; then
		curl -fsSL --retry 3 --retry-delay 1 -o "$dest" "$url"
	else
		wget -q --tries=3 -O "$dest" "$url"
	fi
}

resolve_latest_tag_public() {
	latest_url="https://github.com/${REPO}/releases/latest"
	effective=""
	if [ "$DOWNLOADER" = "curl" ]; then
		effective="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$latest_url" 2>/dev/null || true)"
	else
		effective="$(wget --max-redirect=5 --spider -S "$latest_url" 2>&1 | awk '/^[[:space:]]*[Ll]ocation:/ { loc=$2 } END { gsub(/\r/, "", loc); print loc }' || true)"
	fi
	case "$effective" in
		*/releases/tag/*)
			printf '%s' "${effective##*/releases/tag/}"
			;;
		*)
			return 1
			;;
	esac
}

api_get_release_json() {
	tag_arg="$1"
	dest="$2"
	need_cmd curl
	if [ -n "$tag_arg" ]; then
		api_url="https://api.github.com/repos/${REPO}/releases/tags/${tag_arg}"
	else
		api_url="https://api.github.com/repos/${REPO}/releases/latest"
	fi
	curl -fsSL \
		-H "Authorization: Bearer ${TOKEN}" \
		-H "Accept: application/vnd.github+json" \
		-H "X-GitHub-Api-Version: 2022-11-28" \
		-o "$dest" \
		"$api_url"
}

json_extract_tag() {
	json_file="$1"
	awk '
		match($0, /"tag_name"[[:space:]]*:[[:space:]]*"[^"]+"/) {
			s = substr($0, RSTART, RLENGTH)
			sub(/^"tag_name"[[:space:]]*:[[:space:]]*"/, "", s)
			sub(/"$/, "", s)
			print s
			exit
		}
	' "$json_file"
}

json_extract_asset_url() {
	json_file="$1"
	asset_name="$2"
	awk -v target="$asset_name" '
		BEGIN { RS = "{" }
		{
			if (match($0, /"name"[[:space:]]*:[[:space:]]*"[^"]+"/)) {
				n = substr($0, RSTART, RLENGTH)
				sub(/^"name"[[:space:]]*:[[:space:]]*"/, "", n)
				sub(/"$/, "", n)
				if (n == target && match($0, /https:\/\/api\.github\.com\/repos\/[^"]+\/releases\/assets\/[0-9]+/)) {
					print substr($0, RSTART, RLENGTH)
					exit
				}
			}
		}
	' "$json_file"
}

download_private_asset() {
	asset_url="$1"
	dest="$2"
	signed_url="$(curl -fsS -o /dev/null -w '%{redirect_url}' \
		-H "Authorization: Bearer ${TOKEN}" \
		-H "Accept: application/octet-stream" \
		-H "X-GitHub-Api-Version: 2022-11-28" \
		"$asset_url")"
	if [ -n "$signed_url" ]; then
		curl -fsSL --retry 3 --retry-delay 1 -o "$dest" "$signed_url"
	else
		curl -fsSL --retry 3 --retry-delay 1 \
			-H "Authorization: Bearer ${TOKEN}" \
			-H "Accept: application/octet-stream" \
			-H "X-GitHub-Api-Version: 2022-11-28" \
			-o "$dest" \
			"$asset_url"
	fi
}

sha256_file() {
	target_file="$1"
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$target_file" | awk '{print tolower($1)}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$target_file" | awk '{print tolower($1)}'
	elif command -v openssl >/dev/null 2>&1; then
		openssl dgst -sha256 "$target_file" | awk '{print tolower($NF)}'
	else
		die "No se encontro sha256sum, shasum ni openssl para verificar el archivo descargado."
	fi
}

need_cmd tar
need_cmd awk
need_cmd mktemp

OS="$(detect_os)"
ARCH="$(detect_arch "$OS")"
DOWNLOADER="$(choose_downloader)"

TMP_DIR="$(umask 077 && mktemp -d "${TMPDIR:-/tmp}/whatscli-install.XXXXXX")"
chmod 0700 "$TMP_DIR"

TAG=""
VERSION=""
if [ -n "$VERSION_INPUT" ]; then
	VERSION="${VERSION_INPUT#v}"
	TAG="v${VERSION}"
fi

ARCHIVE_PATH=""
CHECKSUMS_PATH="${TMP_DIR}/checksums.txt"

if [ -n "$BASE_URL" ]; then
	[ -n "$VERSION" ] || die "Define WHATSCLI_VERSION cuando uses WHATSCLI_BASE_URL."
	ARCHIVE_NAME="whatscli_${VERSION}_${OS}_${ARCH}.tar.gz"
	ARCHIVE_PATH="${TMP_DIR}/${ARCHIVE_NAME}"
	BASE_CLEAN="${BASE_URL%/}"
	say "Descargando WhatsCLI v${VERSION} (${OS}/${ARCH})..."
	download_public "${BASE_CLEAN}/${ARCHIVE_NAME}" "$ARCHIVE_PATH"
	download_public "${BASE_CLEAN}/checksums.txt" "$CHECKSUMS_PATH"
elif [ -n "$TOKEN" ]; then
	RELEASE_JSON="${TMP_DIR}/release.json"
	if ! api_get_release_json "$TAG" "$RELEASE_JSON"; then
		die "No se pudo consultar la release en https://github.com/${REPO}. Comprueba el token y que exista al menos una release publicada."
	fi
	if [ -z "$TAG" ]; then
		TAG="$(json_extract_tag "$RELEASE_JSON")"
		[ -n "$TAG" ] || die "No se encontro ninguna release publicada en ${REPO}."
		VERSION="${TAG#v}"
	fi
	ARCHIVE_NAME="whatscli_${VERSION}_${OS}_${ARCH}.tar.gz"
	ARCHIVE_PATH="${TMP_DIR}/${ARCHIVE_NAME}"
	ARCHIVE_API_URL="$(json_extract_asset_url "$RELEASE_JSON" "$ARCHIVE_NAME")"
	CHECKSUMS_API_URL="$(json_extract_asset_url "$RELEASE_JSON" "checksums.txt")"
	[ -n "$ARCHIVE_API_URL" ] || die "No se encontro el archivo ${ARCHIVE_NAME} en la release ${TAG}."
	[ -n "$CHECKSUMS_API_URL" ] || die "No se encontro checksums.txt en la release ${TAG}."
	say "Descargando WhatsCLI ${TAG} (${OS}/${ARCH})..."
	download_private_asset "$ARCHIVE_API_URL" "$ARCHIVE_PATH"
	download_private_asset "$CHECKSUMS_API_URL" "$CHECKSUMS_PATH"
else
	if [ -z "$TAG" ]; then
		if ! TAG="$(resolve_latest_tag_public)"; then
			die "No se pudo obtener la ultima release de https://github.com/${REPO}. Verifica que haya una release publicada (si el repositorio es privado, define GITHUB_TOKEN)."
		fi
		VERSION="${TAG#v}"
	fi
	ARCHIVE_NAME="whatscli_${VERSION}_${OS}_${ARCH}.tar.gz"
	ARCHIVE_PATH="${TMP_DIR}/${ARCHIVE_NAME}"
	DOWNLOAD_BASE="https://github.com/${REPO}/releases/download/${TAG}"
	say "Descargando WhatsCLI ${TAG} (${OS}/${ARCH})..."
	download_public "${DOWNLOAD_BASE}/${ARCHIVE_NAME}" "$ARCHIVE_PATH" || \
		die "No se pudo descargar ${ARCHIVE_NAME} de la release ${TAG}."
	download_public "${DOWNLOAD_BASE}/checksums.txt" "$CHECKSUMS_PATH" || \
		die "No se pudo descargar checksums.txt de la release ${TAG}."
fi

EXPECTED_SHA="$(awk -v file="$ARCHIVE_NAME" '
	{
		f = $2
		sub(/^\*/, "", f)
		if (f == file) {
			print tolower($1)
			exit
		}
	}
' "$CHECKSUMS_PATH")"

if ! printf '%s' "$EXPECTED_SHA" | grep -Eq '^[0-9a-f]{64}$'; then
	die "No se encontro una suma SHA-256 valida para ${ARCHIVE_NAME} en checksums.txt."
fi

ACTUAL_SHA="$(sha256_file "$ARCHIVE_PATH")"
if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
	die "La verificacion SHA-256 fallo para ${ARCHIVE_NAME} (esperado: ${EXPECTED_SHA}, obtenido: ${ACTUAL_SHA})."
fi
say "Suma SHA-256 verificada."

EXTRACT_DIR="${TMP_DIR}/extract"
mkdir -p "$EXTRACT_DIR"
tar -xzf "$ARCHIVE_PATH" -C "$EXTRACT_DIR"

EXTRACTED_BIN="${EXTRACT_DIR}/whatscli"
if [ ! -f "$EXTRACTED_BIN" ] || [ -L "$EXTRACTED_BIN" ]; then
	die "El archivo descargado no contiene un ejecutable 'whatscli' valido."
fi

mkdir -p "$INSTALL_DIR"
TMP_BIN="${INSTALL_DIR}/.whatscli.tmp.$$"
cp "$EXTRACTED_BIN" "$TMP_BIN"
chmod 0755 "$TMP_BIN"
mv -f "$TMP_BIN" "${INSTALL_DIR}/whatscli"
TMP_BIN=""

INSTALLED_BIN="${INSTALL_DIR}/whatscli"
VERSION_OUT="$("$INSTALLED_BIN" --version 2>&1 || true)"
if [ -z "$VERSION_OUT" ]; then
	die "El ejecutable instalado en ${INSTALLED_BIN} no pudo iniciarse."
fi

say "Instalado correctamente: ${INSTALLED_BIN} (${VERSION_OUT})"

case ":${PATH}:" in
	*":${INSTALL_DIR}:"*)
		say ""
		say "Prueba la demo con:  whatscli --demo"
		say "O inicia tu cuenta:  whatscli"
		# Las versiones fijadas con WHATSCLI_VERSION pueden no incluir el comando.
		if "$INSTALLED_BIN" --help 2>/dev/null | grep -q 'update --check'; then
			say "Para actualizar:     whatscli update"
		fi
		;;
	*)
		say ""
		say "Aviso: ${INSTALL_DIR} no esta en tu PATH actual."
		SHELL_NAME="$(basename "${SHELL:-sh}")"
		case "$SHELL_NAME" in
			zsh)
				say "Anadelo a tu PATH con:"
				say "  echo 'export PATH=\"${INSTALL_DIR}:\$PATH\"' >> ~/.zshrc && source ~/.zshrc"
				;;
			bash)
				say "Anadelo a tu PATH con:"
				say "  echo 'export PATH=\"${INSTALL_DIR}:\$PATH\"' >> ~/.bashrc && source ~/.bashrc"
				;;
			fish)
				say "Anadelo a tu PATH con:"
				say "  fish_add_path '${INSTALL_DIR}'"
				;;
			*)
				say "Anadelo a tu PATH con:"
				say "  export PATH=\"${INSTALL_DIR}:\$PATH\""
				;;
		esac
		say "Mientras tanto puedes ejecutar: ${INSTALLED_BIN} --demo"
		;;
esac
