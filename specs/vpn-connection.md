# Especificación: Conexión VPN Principal (OpenVPN 3)

## 1. Visión General
Este módulo central gestiona la conexión hacia la red privada virtual (VPN) utilizando el cliente de línea de comandos `openvpn3`. Engloba la inicialización del entorno (dispositivos de red y demonios del sistema), la gestión de perfiles inyectados, la ejecución y control de la sesión, y la detección del flujo de autenticación externa (Single Sign-On - SSO).

## 2. Objetivos
- Automatizar la preparación del sistema operativo (o contenedor) para soportar interfaces de red virtuales (TUN) y el bus de mensajes del sistema (D-Bus), dependencias estrictas de `openvpn3`.
- Gestionar el ciclo de vida de la sesión VPN (iniciar, detener, verificar estado).
- Detectar automáticamente cuando el servidor de VPN requiere autorización basada en la web (ej. SAML) y extraer la URL de SSO para exponerla al cliente (frontend).

## 3. Inicialización y Requerimientos del Sistema (`startSystemServices`)
Antes de iniciar cualquier conexión, la aplicación garantiza que el entorno operativo esté preparado:
- **Dispositivo TUN**: Si no se encuentra `/dev/net/tun`, la aplicación crea el nodo de dispositivo ejecutando `mknod c 10 200` usando `sudo`.
- **Demonio D-Bus**: Se asegura la existencia de `/run/dbus`, se genera un UUID y se arranca el demonio mediante `dbus-daemon --system --fork`. Esto es crítico para la comunicación interna de `openvpn3`.

## 4. Ingesta y Gestión de Perfiles OpenVPN (`InitVPN`)
- La configuración para el cliente VPN se inyecta mediante las variables de entorno `OPENVPN_PROFILE` y/o `AWSVPN_PROFILE` (al menos una debe estar definida).
- Estas variables deben contener el archivo `.ovpn` codificado en formato **Base64**.
- La aplicación decodifica el perfil seleccionado en tiempo de ejecución y lo almacena físicamente en `/tmp/vpn/servipar.ovpn` (para `openvpn`) o `/tmp/vpn/awsvpn.ovpn` (para `awsvpn`) para ser consumido por `openvpn3`.
- Solo puede existir un perfil VPN conectado a la vez; al iniciar una nueva sesión, se fuerza la desconexión de cualquier sesión previa.

## 5. Diseño de API

### 5.1. `POST /api/start`
- **Descripción**: Inicia el proceso de conexión de la VPN para el perfil indicado.
- **Body (JSON opcional)**: `{"profile": "openvpn" | "awsvpn"}`. Si se omite, selecciona el perfil disponible por defecto (`openvpn` si existe, o `awsvpn`).
- **Flujo de Ejecución**:
  1. Valida que el perfil solicitado esté configurado y escribe el perfil decodificado a disco.
  2. Ejecuta `StopSession()` para garantizar que no haya sesiones previas activas.
  3. Si el perfil contiene la directiva `auth-federate` (AWS Client VPN SAML):
     - Utiliza `/usr/local/bin/acvc-openvpn` (OpenVPN compilado en un stage multi-stage de `ubuntu:22.04` con buffers `TLS_CHANNEL_BUF_SIZE = 64 KB`, `USER_PASS_LEN = 64 KB` y `BUF_SIZE_MAX = 4 MB`), superando el límite de 2 KB de OpenVPN estándar para soportar aserciones `SAMLResponse` completas sin dependencias gráficas ni `systemd`.
     - **Fase 1**: Genera `/tmp/vpn/awsvpn-phase1.ovpn` sin `auth-federate`, ejecuta `sudo acvc-openvpn` con `N/A` / `ACS::35001` y captura tanto el reto `AUTH_FAILED,CRV1:R...:<SID>:...:<URL>` como la IP:Puerto exacta del nodo `[AF_INET]<IP>:<PORT>` que emitió el `SID`.
     - **Callback SAML**: Levanta un servidor HTTP temporal en `:35001` (con `sync.Once` y timeout de 5 minutos) para recibir el `POST` con `SAMLResponse` (limpiando saltos de línea internos del Base64).
     - **Fase 2**: Genera `/tmp/vpn/awsvpn-phase2.ovpn` fijando `remote <IP> <PORT>` (eliminando `remote-random-hostname` para garantizar afinidad de nodo con el `SID`), escribe `CRV1::<SID>::<SAMLResponse>` en `/tmp/vpn/aws-saml-creds.txt` (`0600`) y lanza `sudo acvc-openvpn --dev tun0`. Al recibir `PUSH_REPLY`, aplica en `/etc/resolv.conf` los servidores `dhcp-option DNS` enviados por AWS Client VPN (restaurando el `resolv.conf` original al desconectar) para evitar timeouts contra DNS privados de otros perfiles. Una vez activa la interfaz TUN, elimina las credenciales temporales y reactiva los proxies configurados.
     - Devuelve `auth_required` con la URL de SSO.
  4. En perfiles estándar (`openvpn3`), lanza `sudo openvpn3 session-start --config <configPath>`, despliega la *goroutine* de monitoreo de `tun0` y `openvpn3 log`, y extrae la URL SSO si aplica.
- **Respuestas (JSON)**:
  - **Requiere Autenticación SSO**: Si se encuentra una URL, devuelve `{"status": "auth_required", "url": "https://..."}`. El cliente debe visitar esa URL.
  - **Conectado con Éxito**: Si no hay URL y la interfaz `tun0` está activa, devuelve `{"status": "connected", "profile": "openvpn" | "awsvpn"}`.
  - **Error**: Si falla y no hay `tun0`, devuelve `{"error": "...", "logs": "..."}` con la salida del comando.

### 5.2. `POST /api/stop`
- **Descripción**: Fuerza la terminación de la sesión VPN activa y la limpieza de recursos.
- **Flujo de Ejecución**:
  1. Lanza el comando `sudo openvpn3 session-manage --disconnect --config /tmp/vpn/servipar.ovpn`.
  2. Consulta `openvpn3 sessions-list` para identificar y desconectar forzosamente cualquier sesión remanente por su D-Bus path (`/net/openvpn/v3/sessions/...`), evitando errores de sesiones duplicadas o huérfanas.
  3. Ejecuta `pkill` para terminar procesos clientes o visores de log en segundo plano.
  4. Da de baja y elimina la interfaz virtual `tun0` remanente (`ip link delete tun0`).
- **Respuestas**: Siempre devuelve `{"status": "disconnected"}` tras ejecutar la limpieza.

### 5.3. `GET /api/status`
- **Descripción**: Verifica el estado actual y real de la conexión de red.
- **Flujo de Ejecución**: En lugar de únicamente comprobar la presencia del nombre de la interfaz, valida que la interfaz `tun0`:
  1. Exista.
  2. Tenga la bandera `net.FlagUp` activa.
  3. Cuente con al menos una dirección IP asignada.
- **Respuestas**: Devuelve el estado de conexión, los perfiles disponibles y el perfil activo: `{"connected": true | false, "active_profile": "openvpn" | "awsvpn" | "", "available_profiles": [...]}`.

## 6. Consideraciones para la Integración con UI (`/web`)
- Cuando la interfaz gráfica llama a `/api/start`, debe estar preparada para recibir un estado `auth_required`. Al recibirlo, debe abrir una ventana, iframe o mostrar un enlace interactivo al usuario para que haga click en la `url` provista.
- El polling o refresco de estado debe consultar el endpoint `/api/status`.
