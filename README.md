# comic-opds

Servidor **OPDS 1.2 + OPDS-PSE v1.1** minimalista y de alto rendimiento pensado para leer cómics en **Panels (iPad)** desde una **Raspberry Pi 4**.

## Decisiones de diseño

- **Sin catálogo ni escaneo en segundo plano:** el árbol de directorios del sistema de archivos es la fuente de verdad.
- **100% Go puro (sin CGO):** un único binario estático con la interfaz de administración embebida y soporte nativo de **CBZ (ZIP)** y **CBR (RAR4/RAR5)** mediante detección por *magic bytes*.
- **Optimizado para `.cbr`:**
  - **CBR no sólidos:** acceso aleatorio directo por entrada manteniendo una caché LRU de tablas de cabeceras.
  - **CBR sólidos:** extracción de portada al vuelo sin desempaquetar el archivo; al leer páginas > 0 se descomprime una única vez a una caché *scratch* LRU acotada en disco.
- **Pass-through en streaming:** las páginas se entregan con sus bytes originales sin recodificar (0% CPU extra en red local Wi-Fi).
- **Caché perezosa y acotada:** metadatos en RAM (con volcado ligero opcional) y miniaturas de portada en disco bajo demanda.

## Compilación

```bash
# Binario local (x86_64)
make build

# Raspberry Pi 4 (64-bit / aarch64)
make build-rpi4

# Raspberry Pi 4 (32-bit / armv7)
make build-rpi4-arm32

# Tests
make test
```

## Probar en la Raspberry Pi (`aarch64`, clonando el repo y sin `systemd`)

Antes de instalarlo como servicio del sistema, puedes clonar, compilar y probarlo en primer plano con tu usuario:

1. **Instalar Go en la Raspberry Pi:**
   - **En DietPi (recomendado):**
     ```bash
     sudo dietpi-software install 188
     ```
     *(Descarga automáticamente la última versión oficial de Go para `arm64` en `/usr/local/go/bin`; el `Makefile` la detecta incluso sin reiniciar la sesión SSH.)*
   - **En otro Raspberry Pi OS / Debian sin DietPi:**
     ```bash
     GO_VER=$(curl -fsSL "https://go.dev/VERSION?m=text" | head -n 1)
     curl -fsSL "https://go.dev/dl/${GO_VER}.linux-arm64.tar.gz" -o "/tmp/${GO_VER}.tar.gz"
     mkdir -p "$HOME/.local" && rm -rf "$HOME/.local/go"
     tar -C "$HOME/.local" -xzf "/tmp/${GO_VER}.tar.gz" && rm -f "/tmp/${GO_VER}.tar.gz"
     ```

2. **Clonar el repositorio y compilar de forma nativa:**
   ```bash
   git clone <URL_DE_TU_REPO> ~/comic-opds
   cd ~/comic-opds
   make test
   make build
   ```
   Esto genera el binario nativo en `dist/comic-opds`.

3. **Crear configuración temporal y contraseñas** (sin `sudo` ni tocar `/etc` ni `/var/cache`):
   ```bash
   mkdir -p ~/comic-opds-test
   ./dist/comic-opds init -config ~/comic-opds-test/config.toml

   # Redirigir la caché a la carpeta temporal
   sed -i "s|/var/cache/comic-opds|$HOME/comic-opds-test/cache|" ~/comic-opds-test/config.toml

   # Establecer contraseñas de prueba (admin y lectura OPDS)
   ./dist/comic-opds set-password -role admin -config ~/comic-opds-test/config.toml
   ./dist/comic-opds set-password -role opds -user reader -config ~/comic-opds-test/config.toml
   ```

4. **Arrancar en primer plano para ver logs en directo:**
   ```bash
   ./dist/comic-opds serve -config ~/comic-opds-test/config.toml
   ```
   Escuchará en `0.0.0.0:8090` (OPDS) y `0.0.0.0:8091` (Admin), accesible tanto desde toda la red local (`http://<IP_RASPBERRY>:8090/opds` y `:8091`) como a través de `lighttpd`. Pulsa `Ctrl+C` cuando quieras pararlo.

5. **Verificación rápida desde otra terminal SSH en la Raspberry:**
   ```bash
   curl -u reader:<TU_PASS_OPDS> http://127.0.0.1:8090/opds
   curl -I http://127.0.0.1:8091/admin/login
   ```

6. **Conectar tu `lighttpd` y probar en navegador + Panels:**
   - Añade los bloques de `deploy/lighttpd.conf.example` en `lighttpd` apuntando a `127.0.0.1:8090` y `127.0.0.1:8091` y recarga `lighttpd`.
   - Entra en `https://admin-comics.tudominio.com`, inicia sesión y añade la ruta de tus cómics.
   - En **Panels (iPad)** añade el catálogo `https://opds.tudominio.com/opds` con el usuario `reader` y prueba a navegar carpetas y abrir `.cbr`/`.cbz`.

## Despliegue automático en Raspberry Pi 4 (`systemd` + `lighttpd`)

Una vez validado en pruebas, desde el propio repo clonado (`~/comic-opds`), el script `deploy/install-systemd.sh` detecta automáticamente `dist/comic-opds`, lee todas las rutas `[[roots]]` de `/etc/comic-opds/config.toml` y aplica un modelo de **mínimo privilegio**:
- El usuario del servicio `comicopds` **no** entra en el grupo `dietpi` (queda aislado).
- Las carpetas del catálogo pasan a grupo `comicopds` con `g+rwX`, `setgid` (`g+s`) y ACL por defecto (si `setfacl` está instalado), para que los archivos/carpetas nuevos hereden grupo y permisos automáticamente.
- `--allow-user dietpi` añade `dietpi` al grupo `comicopds` para que puedas gestionar sin `sudo` los `.cbz` y carpetas `bk/` creados por el servicio.
- Genera el *drop-in* `systemd` (`comics-rw.conf`) con `ReadWritePaths` alineado con `[[roots]]`.

```bash
cd ~/comic-opds
sudo ./deploy/install-systemd.sh --allow-user dietpi
```

*(Si añades o cambias `[[roots]]` en `/etc/comic-opds/config.toml`, vuelve a ejecutar `sudo ./deploy/install-systemd.sh --allow-user dietpi --skip-passwords` para realinear `systemd` y permisos).*

Para futuras actualizaciones desde el repo:
```bash
cd ~/comic-opds
git pull && make build && sudo ./deploy/install-systemd.sh --skip-passwords
```

## Herramientas CLI para detectar y convertir `.cbr` sólidos a `.cbz`

Los archivos `.cbr` **sólidos** penalizan el acceso aleatorio en cómics largos. El propio binario `comic-opds` incluye utilidades en Go puro (sin instalar `unrar` ni `zip`) para detectarlos y convertirlos a `.cbz` en modo `STORE` (acceso directo instantáneo):

```bash
# 1. Ver qué archivos son CBR sólidos en una carpeta (o un archivo concreto)
comic-opds inspect -only-solid /ruta/a/tus/comics

# 2. Simular la conversión sin tocar nada en disco
comic-opds convert-solid -dry-run /ruta/a/tus/comics

# 3. Convertir solo los CBR sólidos a CBZ (mueve cada .cbr original a una carpeta bk/ en el mismo path)
comic-opds convert-solid /ruta/a/tus/comics

# 4. Optimizar tomos gigantes (CBR o CBZ) en modo seguro para Raspberry Pi (1 core, baja RAM y prioridad mínima de CPU/disco):
GOMEMLIMIT=256MiB nice -n 19 ionice -c 3 comic-opds optimize -max-width 2000 -quality 82 -workers 1 /ruta/a/tus/comics

# (En PC de escritorio puedes acelerar con -workers 6)

# (Si prefieres que la carpeta de respaldo quede oculta en Panels, usa -backup-dir .bk)
# 5. O borrar el original directamente tras verificar el nº de páginas
comic-opds convert-solid -delete-original /ruta/a/tus/comics
```

*(También puedes pasar `-all-cbr` para convertir todos los `.cbr`, no solo los sólidos, y `-verbose` en `comic-opds serve` si quieres activar logs de cada petición HTTP para depuración.)*

Si prefieres hacerlo paso a paso de forma manual:

1. **Crear usuario dedicado y directorios:**
   ```bash
   sudo useradd --system --no-create-home --shell /usr/sbin/nologin comicopds
   # Si tus cómics pertenecen a otro grupo (ej. pi o media), añade comicopds a ese grupo:
   # sudo usermod -aG pi comicopds

   sudo mkdir -p /etc/comic-opds /var/cache/comic-opds
   sudo chown comicopds:comicopds /etc/comic-opds /var/cache/comic-opds
   sudo chmod 750 /etc/comic-opds /var/cache/comic-opds
   ```

2. **Instalar el binario y la configuración inicial:**
   ```bash
   sudo install -m 755 dist/comic-opds-linux-arm64 /usr/local/bin/comic-opds
   sudo -u comicopds /usr/local/bin/comic-opds init -config /etc/comic-opds/config.toml
   ```

3. **Ajustar puertos libres** en `/etc/comic-opds/config.toml` (por defecto `0.0.0.0:8090` para OPDS y `0.0.0.0:8091` para Admin).

4. **Establecer contraseñas (sin exponerlas en historial ni `systemd`):**
   ```bash
   sudo -u comicopds /usr/local/bin/comic-opds set-password -role admin -config /etc/comic-opds/config.toml
   sudo -u comicopds /usr/local/bin/comic-opds set-password -role opds -user reader -config /etc/comic-opds/config.toml
   ```

5. **Activar servicio `systemd`:**
   ```bash
   sudo cp deploy/comic-opds.service /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl enable --now comic-opds
   sudo systemctl status comic-opds
   ```

6. **Configurar `lighttpd`:** adapta `deploy/lighttpd.conf.example` con tus subdominios y puertos elegidos.

7. **Conectar Panels en el iPad:** añade un catálogo OPDS apuntando a `https://opds.tudominio.com/opds` con las credenciales de lectura configuradas.
