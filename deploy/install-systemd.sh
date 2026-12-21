#!/usr/bin/env bash
set -euo pipefail

# Automated systemd installer/updater for comic-opds on Raspberry Pi.
# Usage:
#   sudo ./deploy/install-systemd.sh [options]
#
# Options:
#   --binary PATH         Path to comic-opds binary (auto-detects dist/comic-opds-linux-<arch> if omitted)
#   --comics-group GROUP  Add service user 'comicopds' to GROUP so it can read your comics folder
#   --skip-passwords      Skip interactive password prompts (useful for unattended upgrades)
#   -h, --help            Show this help

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

SERVICE_NAME="comic-opds"
SERVICE_USER="comicopds"
INSTALL_BIN="/usr/local/bin/comic-opds"
CONFIG_DIR="/etc/comic-opds"
CONFIG_FILE="${CONFIG_DIR}/config.toml"
CACHE_DIR="/var/cache/comic-opds"
UNIT_SRC="${SCRIPT_DIR}/comic-opds.service"
UNIT_DST="/etc/systemd/system/comic-opds.service"

BINARY_SRC=""
COMICS_GROUP=""
SKIP_PASSWORDS=0

usage() {
  sed -n '3,12p' "$0" | sed 's/^# \{0,1\}//'
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --binary)
      BINARY_SRC="${2:-}"
      shift 2
      ;;
    --comics-group)
      COMICS_GROUP="${2:-}"
      shift 2
      ;;
    --skip-passwords)
      SKIP_PASSWORDS=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Error: opción desconocida: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ "${EUID}" -ne 0 ]]; then
  echo "Error: ejecuta este script con sudo (sudo $0 ...)" >&2
  exit 1
fi

# Auto-detect binary if --binary was not specified.
if [[ -z "${BINARY_SRC}" ]]; then
  ARCH="$(uname -m)"
  if [[ -f "${REPO_DIR}/dist/comic-opds" ]]; then
    BINARY_SRC="${REPO_DIR}/dist/comic-opds"
  else
    case "${ARCH}" in
      aarch64|arm64)
        BINARY_SRC="${REPO_DIR}/dist/comic-opds-linux-arm64"
        ;;
      armv7l|armv7)
        BINARY_SRC="${REPO_DIR}/dist/comic-opds-linux-armv7"
        ;;
      x86_64|amd64)
        BINARY_SRC="${REPO_DIR}/dist/comic-opds"
        ;;
      *)
        echo "Error: arquitectura no reconocida (${ARCH}); usa --binary <ruta>" >&2
        exit 1
        ;;
    esac
  fi
fi

if [[ ! -f "${BINARY_SRC}" ]]; then
  echo "Error: no se encuentra el binario en ${BINARY_SRC}" >&2
  echo "Pásalo explícitamente con: sudo $0 --binary /ruta/a/comic-opds" >&2
  exit 1
fi

if [[ ! -f "${UNIT_SRC}" ]]; then
  echo "Error: no se encuentra el archivo de unidad en ${UNIT_SRC}" >&2
  exit 1
fi

echo "==> 1/6 Configurando usuario de sistema '${SERVICE_USER}'..."
if ! id -u "${SERVICE_USER}" >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin "${SERVICE_USER}"
  echo "    Usuario '${SERVICE_USER}' creado."
else
  echo "    Usuario '${SERVICE_USER}' ya existe."
fi

if [[ -n "${COMICS_GROUP}" ]]; then
  if getent group "${COMICS_GROUP}" >/dev/null 2>&1; then
    usermod -aG "${COMICS_GROUP}" "${SERVICE_USER}"
    echo "    Añadido '${SERVICE_USER}' al grupo '${COMICS_GROUP}'."
  else
    echo "Error: el grupo '${COMICS_GROUP}' no existe." >&2
    exit 1
  fi
fi

echo "==> 2/6 Creando directorios (${CONFIG_DIR}, ${CACHE_DIR})..."
mkdir -p "${CONFIG_DIR}" "${CACHE_DIR}"
chown "${SERVICE_USER}:${SERVICE_USER}" "${CONFIG_DIR}" "${CACHE_DIR}"
chmod 750 "${CONFIG_DIR}" "${CACHE_DIR}"

echo "==> 3/6 Instalando binario en ${INSTALL_BIN}..."
if systemctl is-active --quiet "${SERVICE_NAME}" 2>/dev/null; then
  systemctl stop "${SERVICE_NAME}"
fi
install -m 755 "${BINARY_SRC}" "${INSTALL_BIN}"

echo "==> 4/6 Verificando configuración en ${CONFIG_FILE}..."
if [[ ! -f "${CONFIG_FILE}" ]]; then
  sudo -u "${SERVICE_USER}" "${INSTALL_BIN}" init -config "${CONFIG_FILE}"
  echo "    Configuración inicial creada en ${CONFIG_FILE}."
else
  chown "${SERVICE_USER}:${SERVICE_USER}" "${CONFIG_FILE}"
  chmod 600 "${CONFIG_FILE}"
  echo "    Se conserva la configuración existente en ${CONFIG_FILE}."
fi

if [[ "${SKIP_PASSWORDS}" -eq 0 ]]; then
  # Check if admin or opds password_hash is still empty.
  ADMIN_EMPTY=$(awk '/^\[admin\]/{f=1;next} /^\[/{f=0} f && /^password_hash\s*=\s*""/ || f && /^password_hash\s*=\s*'\'''\''/{print "yes"}' "${CONFIG_FILE}" || true)
  OPDS_EMPTY=$(awk '/^\[opds\]/{f=1;next} /^\[/{f=0} f && /^password_hash\s*=\s*""/ || f && /^password_hash\s*=\s*'\'''\''/{print "yes"}' "${CONFIG_FILE}" || true)

  if [[ -n "${ADMIN_EMPTY}" ]]; then
    echo "==> Configurando contraseña de administrador (/admin)..."
    sudo -u "${SERVICE_USER}" "${INSTALL_BIN}" set-password -role admin -config "${CONFIG_FILE}"
  fi
  if [[ -n "${OPDS_EMPTY}" ]]; then
    echo "==> Configurando contraseña de lectura OPDS (Panels)..."
    sudo -u "${SERVICE_USER}" "${INSTALL_BIN}" set-password -role opds -config "${CONFIG_FILE}"
  fi
fi

echo "==> 5/6 Instalando servicio systemd en ${UNIT_DST}..."
install -m 644 "${UNIT_SRC}" "${UNIT_DST}"
systemctl daemon-reload
systemctl enable "${SERVICE_NAME}"
systemctl restart "${SERVICE_NAME}"

echo "==> 6/6 Estado del servicio:"
systemctl --no-pager --full status "${SERVICE_NAME}" || true

echo
echo "Instalación completada."
echo "  - Logs en vivo:  journalctl -u ${SERVICE_NAME} -f"
echo "  - Config:        ${CONFIG_FILE}"
echo "  - Recuerda activar los vhosts en lighttpd (ver deploy/lighttpd.conf.example)."
