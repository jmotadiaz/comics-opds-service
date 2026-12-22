#!/usr/bin/env bash
set -euo pipefail

# Automated systemd installer/updater for comic-opds on Raspberry Pi.
# Aligns systemd ReadWritePaths and group write permissions directly with [[roots]] in config.toml.
#
# Usage:
#   sudo ./deploy/install-systemd.sh [options]
#
# Options:
#   --binary PATH         Path to comic-opds binary (auto-detects dist/comic-opds if omitted)
#   --comics-group GROUP  Add 'comicopds' to GROUP and apply g+rwX on all [[roots]] in config.toml
#   --skip-chmod          Do not run chmod g+rwX on catalog roots (still configures systemd ReadWritePaths)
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
DROPIN_DIR="/etc/systemd/system/comic-opds.service.d"
DROPIN_FILE="${DROPIN_DIR}/comics-rw.conf"

BINARY_SRC=""
COMICS_GROUP=""
SKIP_CHMOD=0
SKIP_PASSWORDS=0

usage() {
  sed -n '3,15p' "$0" | sed 's/^# \{0,1\}//'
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
    --skip-chmod)
      SKIP_CHMOD=1
      shift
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

echo "==> 1/7 Configurando usuario de sistema '${SERVICE_USER}'..."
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

echo "==> 2/7 Creando directorios (${CONFIG_DIR}, ${CACHE_DIR})..."
mkdir -p "${CONFIG_DIR}" "${CACHE_DIR}"
chown "${SERVICE_USER}:${SERVICE_USER}" "${CONFIG_DIR}" "${CACHE_DIR}"
chmod 750 "${CONFIG_DIR}" "${CACHE_DIR}"

echo "==> 3/7 Instalando binario en ${INSTALL_BIN}..."
if systemctl is-active --quiet "${SERVICE_NAME}" 2>/dev/null; then
  systemctl stop "${SERVICE_NAME}"
fi
install -m 755 "${BINARY_SRC}" "${INSTALL_BIN}"

echo "==> 4/7 Verificando configuración en ${CONFIG_FILE}..."
if [[ ! -f "${CONFIG_FILE}" ]]; then
  sudo -u "${SERVICE_USER}" "${INSTALL_BIN}" init -config "${CONFIG_FILE}"
  echo "    Configuración inicial creada en ${CONFIG_FILE}."
else
  chown "${SERVICE_USER}:${SERVICE_USER}" "${CONFIG_FILE}"
  chmod 600 "${CONFIG_FILE}"
  echo "    Se conserva la configuración existente en ${CONFIG_FILE}."
fi

if [[ "${SKIP_PASSWORDS}" -eq 0 ]]; then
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

echo "==> 5/7 Alineando permisos y ReadWritePaths de systemd con [[roots]] de ${CONFIG_FILE}..."
mapfile -t ROOT_PATHS < <(sudo -u "${SERVICE_USER}" "${INSTALL_BIN}" print-roots -config "${CONFIG_FILE}" 2>/dev/null || true)

if [[ "${#ROOT_PATHS[@]}" -gt 0 ]]; then
  mkdir -p "${DROPIN_DIR}"
  {
    echo "# Auto-generated by install-systemd.sh from [[roots]] in ${CONFIG_FILE}"
    echo "[Service]"
    for p in "${ROOT_PATHS[@]}"; do
      [[ -z "${p}" ]] && continue
      # Escape quotes if any for systemd ReadWritePaths
      escaped="${p//\"/\\\"}"
      echo "ReadWritePaths=\"${escaped}\""
    done
  } > "${DROPIN_FILE}"
  chmod 644 "${DROPIN_FILE}"
  echo "    Generado ${DROPIN_FILE} con ${#ROOT_PATHS[@]} ruta(s) del catálogo."

  if [[ "${SKIP_CHMOD}" -eq 0 ]]; then
    for p in "${ROOT_PATHS[@]}"; do
      [[ -z "${p}" || ! -d "${p}" ]] && continue
      if [[ -n "${COMICS_GROUP}" ]]; then
        echo "    Aplicando grupo '${COMICS_GROUP}' y permisos g+rwX en ${p}..."
        chgrp -R "${COMICS_GROUP}" "${p}" 2>/dev/null || echo "    Aviso: chgrp omitido en ${p} (¿FS NTFS/exFAT?)."
      else
        echo "    Aplicando permisos g+rwX en ${p}..."
      fi
      chmod -R g+rwX "${p}" 2>/dev/null || echo "    Aviso: chmod omitido en ${p} (¿FS NTFS/exFAT?)."
      find "${p}" -type d -exec chmod g+s {} + 2>/dev/null || true
    done
  fi
else
  rm -f "${DROPIN_FILE}"
  echo "    Aviso: aún no hay [[roots]] en ${CONFIG_FILE}."
  echo "    Añade [[roots]] en ${CONFIG_FILE} y vuelve a ejecutar este script con --skip-passwords."
fi

echo "==> 6/7 Instalando servicio systemd en ${UNIT_DST}..."
install -m 644 "${UNIT_SRC}" "${UNIT_DST}"
systemctl daemon-reload
systemctl enable "${SERVICE_NAME}"
systemctl restart "${SERVICE_NAME}"

echo "==> 7/7 Estado del servicio:"
systemctl --no-pager --full status "${SERVICE_NAME}" || true

echo
echo "Instalación completada."
echo "  - Logs en vivo:  journalctl -u ${SERVICE_NAME} -f"
echo "  - Config:        ${CONFIG_FILE}"
echo "  - Drop-in RW:    ${DROPIN_FILE}"
