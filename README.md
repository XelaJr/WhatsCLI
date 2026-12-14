# WhatsCLI

WhatsApp en la terminal, con chats y grupos a la izquierda, historial a la derecha y una línea para escribir. Puedes usar el teclado o el ratón. Funciona como un dispositivo vinculado y guarda la sesión y el historial local en una base SQLCipher.

![WhatsCLI en una terminal de 110 columnas, con una conversación ficticia y un borrador](docs/demo.png)

**Cliente personal no oficial.** Usa [whatsmeow](https://github.com/tulir/whatsmeow) para la conexión multidispositivo. WhatsApp puede cambiar el protocolo o restringir una cuenta. Revisa sus [condiciones de uso en el EEE](https://www.whatsapp.com/legal/terms-of-service-eea) antes de vincular el móvil. Usa un equipo de confianza en el que tengas permiso para instalarlo.

## Empezar

Si ya tienes el ejecutable, prueba primero la demo. Las conversaciones son ficticias, los envíos se simulan y los datos de la demo se descartan al cerrar.

```sh
whatscli --demo
```

Para utilizar tu cuenta, abre `whatscli` en una terminal interactiva. En el móvil, entra en **WhatsApp → Dispositivos vinculados → Vincular un dispositivo** y escanea el QR. No lo compartas. Si no cabe, reduce el zoom o amplía la ventana hasta el tamaño que indica la aplicación.

Deja abierta la sesión durante la primera sincronización. WhatsApp decide cuánto historial entrega. Puedes salir con **Ctrl+C** y volver con `whatscli`. El cliente recuperará la sesión mientras siga vinculada y puedas desbloquear el perfil. Si WhatsApp la revoca, tendrás que volver a escanear el QR.

La clave se guarda en el llavero del sistema. Si no está disponible, WhatsCLI te permite crear una frase de paso. En ese caso tendrás que escribirla al abrir el perfil. Es independiente del proceso de vinculación. Consulta [cómo se protegen y eliminan los datos](SECURITY.md).

## Compilar e instalar

El desarrollo y las pruebas locales se han hecho en Linux x86-64. El controlador de [SQLCipher](https://github.com/omnilium/go-sqlcipher) también admite Linux ARM64 y macOS con Apple Silicon. En Windows usa un entorno Linux con WSL y una frase de paso si no hay llavero.

Necesitas Go 1.26.12 o posterior, un compilador C, Make y los archivos de desarrollo de OpenSSL. El proyecto fija Go 1.27.5 como herramienta preferida. En Debian o Ubuntu, los paquetes de sistema son `build-essential` y `libssl-dev`. En Arch y CachyOS usa `base-devel`, `openssl` y `go`. En macOS instala las herramientas de línea de comandos de Xcode y `brew install go openssl`.

```sh
git clone https://github.com/XelaJr/WhatsCLI.git
cd WhatsCLI
make build
./bin/whatscli --demo
make install
```

La instalación deja el ejecutable en `~/.local/bin/whatscli`. Si esa carpeta no está en tu PATH, puedes ejecutar el binario por la ruta completa o usar `make install BINDIR=/ruta/elegida`. Para actualizar, cierra las sesiones activas, descarga los cambios y vuelve a ejecutar `make install`.

## Atajos

| Tecla | Acción |
|---|---|
| ↑ ↓ o j k | Elegir un chat |
| Intro o Tab | Abrir la conversación |
| Esc | Volver o cancelar la acción actual |
| / o Ctrl+K | Filtrar por nombre o identificador |
| Ctrl+G | Alternar chats y grupos |
| Ctrl+F | Buscar mensajes dentro del chat |
| Re Pág, Av Pág o rueda | Recorrer el historial |
| Ctrl+Fin | Volver a los últimos mensajes |
| Ctrl+R | Elegir con ↑ ↓ el mensaje al que responder |
| Ctrl+J | Insertar un salto de línea |
| Intro mientras escribes | Enviar al destinatario visible |
| Ctrl+P | Ocultar o volver a mostrar el contenido |
| F1 | Ver la ayuda completa y el identificador de destino |
| Ctrl+C | Cerrar y descartar los borradores |

Al abrir un chat se actualiza el contador local. Las consultas JSON y MCP no lo modifican. Si pierdes el foco, las terminales compatibles ocultan automáticamente la conversación. **Ctrl+P solo oculta la pantalla**. Para dejar el ordenador, bloquéalo. Usa `NO_COLOR=1 whatscli` si prefieres los colores de tu terminal.

## Comandos

```sh
whatscli login
whatscli status --json
whatscli chats --filter unread
whatscli chats -q "Clara" --json
whatscli search "billetes" --sync
whatscli --offline
whatscli --help
```

`chats`, `messages` y `search` leen el historial local. Añade `--sync` para esperar los cambios pendientes o utiliza `whatscli sync`. Con `--offline` la interfaz es de solo lectura y puede mostrar información anterior a un cambio en el móvil.

Los ejemplos de envío usan la demo. Copia el identificador exacto de `chats`. Los nombres pueden repetirse o cambiar.

```sh
whatscli --demo messages 12025550101@s.whatsapp.net --limit 5
printf '%s\n' 'Nos vemos el sábado' | whatscli --demo send --to 12025550101@s.whatsapp.net --stdin
printf '%s\n' 'Nos vemos el sábado' | whatscli --demo send --to 12025550101@s.whatsapp.net --stdin --confirm --key salida-001 --json
```

El primer `send` comprueba el destinatario. Para transmitir un mensaje hace falta `--confirm` y una clave de operación. Si se pierde la confirmación del servidor, comprueba el chat antes de reintentar. Reutiliza la misma clave para la misma operación.

## Agentes de IA

Puedes usar la CLI con `--json` o iniciar un servidor MCP por entrada y salida estándar. El siguiente ejemplo habilita la lectura de un único chat ficticio.

```sh
whatscli --demo mcp --allow-chat 12025550101@s.whatsapp.net
```

MCP ofrece `status`, `list_chats`, `read_messages` y `search_messages`. Solo anuncia `send_text` cuando el propietario habilita `--allow-send` con destinatarios concretos. Para trabajar a la vez con la interfaz y un agente, inicia primero `whatscli --share` para lectura, o `whatscli --share-send` para lectura y escritura. Esto da acceso a otros procesos del mismo usuario del sistema. Lee la [guía de integración y permisos](docs/agentes.md) antes de usar datos reales.

## Alcance

Se pueden leer, buscar, enviar y responder mensajes de texto en conversaciones individuales y de grupo ya sincronizadas. La interfaz identifica los adjuntos compatibles y sus descripciones, sin descargar el archivo. No incluye llamadas, reproducción multimedia, envío de archivos ni creación de grupos. Los mensajes de una sola visualización se dejan para el móvil.

Para desvincular este dispositivo y retirar los datos locales usa `whatscli logout --confirm`. Si perdiste el acceso al perfil, retira primero el dispositivo desde el móvil y consulta [la recuperación de un perfil](SECURITY.md#recuperación-y-borrado).

## Desarrollo

```sh
make check
make audit
make bench
make bench-cli
```

`make check` verifica módulos, ejecuta `go vet` y las pruebas con detector de carreras. Después prueba la terminal, la CLI y MCP con datos ficticios. Este último paso usa Python 3 sin paquetes adicionales. `make audit` consulta la base de vulnerabilidades de Go. Los [resultados y las condiciones de las pruebas](docs/pruebas.md) separan los tiempos del almacén, la interfaz y los procesos completos.
