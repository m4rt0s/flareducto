# Flareducto

Flareducto conecta tus servicios Docker a un túnel de Cloudflare. Tú eliges qué contenedores gestionar mediante etiquetas y Flareducto sincroniza las rutas y los registros DNS correspondientes cuando detecta cambios en Docker.

El panel web muestra las rutas gestionadas, las que ya existen en el túnel, los registros DNS, las políticas de Access y los últimos 500 mensajes del servicio. Puedes buscar rutas por dominio o servicio y filtrarlas por estado.

## Instalación rápida

Necesitas Docker Compose, una zona DNS en Cloudflare y un túnel existente con `cloudflared` en marcha. **`cloudflared` debe compartir una red Docker con los servicios de origen** para poder resolver sus nombres y acceder a sus puertos internos.

1. Descarga el repositorio y crea el archivo de configuración.

   ```sh
   git clone https://github.com/m4rt0s/flareducto.git
   cd flareducto
   cp env.example .env
   chmod 600 .env
   ```

2. Rellena `.env` con el token de Cloudflare y los identificadores de cuenta, zona y túnel.

   ```dotenv
   CF_API_TOKEN=tu_token
   CF_ACCOUNT_ID=id_de_la_cuenta
   CF_ZONE_ID=id_de_la_zona
   CF_TUNNEL_ID=id_del_tunel
   ```

3. Levanta Flareducto y abre el panel en `http://IP_DEL_HOST:9091`.

   ```sh
   docker compose up -d
   docker compose logs -f flareducto
   ```

Compose descarga la [imagen publicada en GHCR](https://github.com/m4rt0s/flareducto/pkgs/container/flareducto), disponible para `linux/amd64` y `linux/arm64`.

## Gestionar un servicio

Añade estas etiquetas al servicio en su archivo Compose y vuelve a aplicar ese Compose. Si la zona es `example.com`, el ejemplo configura `grafana.example.com` con origen `http://grafana:3000`, siempre que `grafana` sea el nombre del contenedor en la red compartida con `cloudflared`.

```yaml
labels:
  flareducto.enable: "true"
  flareducto.host: "grafana"
  flareducto.port: "3000"
```

| Etiqueta | Comportamiento |
| --- | --- |
| `flareducto.enable` | Activa la gestión del contenedor con `"true"`. |
| `flareducto.host` | Acepta un subdominio o un nombre completo de la zona. Si se omite, usa el nombre del contenedor. |
| `flareducto.protocol` | Protocolo del origen. Por defecto, `http`. |
| `flareducto.port` | Puerto interno del servicio. Si se omite, usa el menor puerto interno TCP entre los publicados, o `80` si no hay ninguno. |
| `flareducto.path` | Ruta opcional que se añade a la URL del origen. |
| `flareducto.access` | Nombre de una política reutilizable de Cloudflare Access que se aplica a la ruta. |
| `flareducto.origin.*` | Parámetros de conexión entre `cloudflared` y el servicio. |

Los ajustes disponibles de `origin` son `http2Origin`, `noTLSVerify`, `disableChunkedEncoding`, `noHappyEyeballs`, `connectTimeout`, `keepAliveConnections`, `keepAliveTimeout`, `tcpKeepAlive`, `tlsTimeout`, `httpHostHeader`, `originServerName` y `proxyType`. Por ejemplo, `flareducto.origin.connectTimeout: "10"` establece 10 segundos de espera de conexión al origen.

Cuando un contenedor gestionado se detiene o desaparece, su ruta queda pendiente de borrado. Si vuelve dentro del plazo de gracia, Flareducto cancela el borrado. La revisión periódica cubre los cambios que se pierdan si se interrumpe la conexión de eventos de Docker.

## Permisos y acceso al panel

Crea un token limitado a la cuenta y la zona que gestiona Flareducto. Para el túnel y DNS, concede **Cloudflare Tunnel: Edit**, **Account Settings: Read**, **DNS: Edit** y **Zone: Read**. Para consultar aplicaciones y políticas de Access, añade **Access: Apps and Policies: Read**. Si usas la etiqueta `flareducto.access`, concede **Edit** para que Flareducto pueda aplicar la política. [Permisos de tokens de Cloudflare](https://developers.cloudflare.com/fundamentals/api/reference/permissions/)

`CF_API_EMAIL` y `CF_API_KEY` permiten usar una clave global cuando no hay token. Una clave global tiene un alcance mucho mayor que un token limitado.

**El panel permite borrar rutas y carece de autenticación propia.** Restringe el puerto 9091 a una red de confianza. Para acceder desde fuera, usa una VPN o un proxy con autenticación.

El Compose incluido usa un [proxy del socket Docker](https://github.com/Tecnativa/docker-socket-proxy) para permitir las lecturas de contenedores y eventos. Solo el proxy monta el socket. Mantén su puerto 2375 dentro de la red de Compose.

## Variables opcionales

| Variable | Valor predeterminado | Para qué sirve |
| --- | --- | --- |
| `FLAREDUCTO_WATCH_INTERVAL` | `60000` en `env.example`, `1000` si se omite la variable | Intervalo de reconciliación de respaldo, en milisegundos. |
| `FLAREDUCTO_DELETE_GRACE_PERIOD_MS` | `300000` (5 minutos) | Tiempo que una ruta puede permanecer inactiva antes de que se borre. Usa `0` para quitar el plazo de gracia. |
| `WEB_UI_PORT` | `9091` | Puerto del panel. Para cambiarlo con el Compose incluido, ajusta también el puerto publicado. |
| `LOG_LEVEL` | `info` | Nivel de los registros. Usa `debug` para ver los tiempos de cada fase de reconciliación. |

## Actualización y diagnóstico

Antes de actualizar, guarda una copia de `./data/flareducto.json`. Usa un único proceso de Flareducto por directorio de datos.

```sh
docker compose pull flareducto
docker compose up -d flareducto
```

- **El panel muestra «Sincronizando».** Espera a que termine el primer ciclo. El panel muestra los errores de Docker, Cloudflare o el estado local si falla esa sincronización.
- **Una ruta aparece como no gestionada.** Comprueba que su contenedor está en marcha, tiene `flareducto.enable: "true"` y usa el mismo dominio que la regla del túnel.
- **Cloudflare devuelve 502.** Revisa que `cloudflared` y el servicio comparten una red Docker y que la etiqueta de puerto apunta al puerto interno correcto.
- **El contenedor está en estado `unhealthy`.** Consulta `docker compose logs flareducto docker-socket-proxy`. El endpoint `/healthz` comprueba si Flareducto puede consultar Docker.

## Desarrollo

La aplicación está escrita en Go y el binario incluye los recursos del panel. Las pruebas usan servicios Docker y Cloudflare simulados en localhost.

```sh
go build ./cmd/flareducto
go test -race ./...
go vet ./...
```

## Licencia

Flareducto se distribuye bajo la [licencia MIT](LICENSE): puedes usarlo, copiarlo, modificarlo y redistribuirlo, también en proyectos comerciales, siempre que conserves el aviso de copyright y la licencia.

Creado por [Martos (m4rt0s)](https://github.com/m4rt0s). Si lo usas o lo adaptas, menciónalo en tu README con un enlace a este repositorio.
