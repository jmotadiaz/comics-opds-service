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

## Probar en la Raspberry Pi (sin `systemd`)

Antes de instalarlo como servicio del sistema, puedes probarlo en primer plano con tu propio usuario:

1. **Comprobar arquitectura de la Raspberry Pi:**
   ```bash
   uname -m
   # aarch64 -> usa dist/comic-opds-linux-arm64
   # armv7l  -> usa dist/comic-opds-linux-armv7
   ```

2. **Copiar el binario a una carpeta temporal de pruebas en la Raspberry** (desde tu PC):
   ```bash
   ssh pi@<IP_RASPBERRY> "mkdir -p ~/comic-opds-test"
   scp dist/comic-opds-linux-arm64 pi@<IP_RASPBERRY>:~/comic-opds-test/comic-opds
   ```

3. **Crear configuración temporal y contraseñas** (en la Raspberry):
   ```bash
   cd ~/comic-opds-test
   chmod +x ./comic-opds
   ./comic-opds init -config ./config.toml

   # Usar caché local temporal en lugar de /var/cache/comic-opds
   sed -i "s|/var/cache/comic-opds|$HOME/comic-opds-test/cache|" ./config.toml

   # Establecer contraseñas de prueba (admin y lector OPDS)
   ./comic-opds set-password -role admin -config ./config.toml
   ./comic-opds set-password -role opds -user reader -config ./config.toml
   ```

4. **Arrancar en primer plano para ver logs en directo:**
   ```bash
   ./comic-opds serve -config ./config.toml
   ```
   Escuchará en `127.0.0.1:8090` (OPDS) y `127.0.0.1:8091` (Admin). Pulsa `Ctrl+C` cuando quieras pararlo.

5. **Verificación rápida desde otra terminal SSH en la Raspberry:**
   ```bash
   curl -u reader:<TU_PASS_OPDS> http://127.0.0.1:8090/opds
   curl -I http://127.0.0.1:8091/admin/login
   ```

6. **Conectar tu `lighttpd` (o probar en LAN) y abrir `/admin` + Panels:**
   - Añade los bloques de `deploy/lighttpd.conf.example` en `lighttpd` apuntando a `127.0.0.1:8090` y `127.0.0.1:8091` y recarga `lighttpd`.
   - Entra en `https://admin-comics.tudominio.com`, inicia sesión y añade la ruta de tus cómics.
   - En **Panels (iPad)** añade el catálogo `https://opds.tudominio.com/opds` con el usuario `reader` y prueba a navegar carpetas y abrir `.cbr`/`.cbz`.

## Despliegue automático en Raspberry Pi 4 (`systemd` + `lighttpd`)

Una vez validado en pruebas, el script `deploy/install-systemd.sh` automatiza toda la instalación (`comicopds` user, permisos, `/etc/comic-opds/config.toml`, contraseñas y unidad `systemd`):

```bash
# Desde el directorio del proyecto (o copiando deploy/ y el binario a la Raspberry):
sudo ./deploy/install-systemd.sh --binary ~/comic-opds-test/comic-opds --comics-group pi
```

*(Cambia `--comics-group pi` por el grupo propietario de tu carpeta de cómics si `comicopds` necesita pertenecer a él para leerlos; si tus cómics tienen lectura para otros `o+rX`, puedes omitir `--comics-group`).*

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

3. **Ajustar puertos libres** en `/etc/comic-opds/config.toml` (por defecto `127.0.0.1:8090` para OPDS y `127.0.0.1:8091` para Admin).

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
