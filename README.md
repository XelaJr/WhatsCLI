# WhatsCLI

WhatsApp en la terminal de **Linux, macOS y Windows 11 x64**, con chats y grupos a la izquierda, historial a la derecha y una línea para escribir. Puedes usar el teclado o el ratón. Funciona como un dispositivo vinculado y guarda la sesión y el historial local en una base SQLCipher.

![WhatsCLI en una terminal de 110 columnas, con una conversación ficticia y un borrador](docs/demo.png)

**Cliente personal no oficial.** Usa [whatsmeow](https://github.com/tulir/whatsmeow) para la conexión multidispositivo. WhatsApp puede cambiar el protocolo o restringir una cuenta. Revisa sus [condiciones de uso en el EEE](https://www.whatsapp.com/legal/terms-of-service-eea) antes de vincular el móvil. Usa un equipo de confianza en el que tengas permiso para instalarlo.

## Instalación rápida

No necesitas Go, compiladores ni WSL. Los instaladores descargan la [última versión estable](https://github.com/XelaJr/WhatsCLI/releases/latest) para tu sistema desde GitHub Releases y verifican su suma SHA-256 con `checksums.txt`. El ejecutable incluye SQLCipher y OpenSSL.

### Linux y macOS (x86_64 y arm64)

```sh
curl -fsSL https://raw.githubusercontent.com/XelaJr/WhatsCLI/main/scripts/install.sh | sh
```

Instala el binario en `~/.local/bin/whatscli`. Si esa carpeta no está en tu `PATH`, el instalador te muestra el comando exacto para añadirla.

### Windows 11 x64 (PowerShell)

```powershell
irm https://raw.githubusercontent.com/XelaJr/WhatsCLI/main/scripts/install.ps1 | iex
```

Instala el binario nativo en `%LOCALAPPDATA%\Programs\WhatsCLI\whatscli.exe` y añade la carpeta al `PATH` del usuario. Si tenías otra terminal abierta, vuelve a abrirla.

- Para fijar una versión concreta, define `WHATSCLI_VERSION` con una etiqueta como `v0.2.0`. Quita esa variable para volver a instalar la última versión estable.
- Para elegir la carpeta de destino, define `WHATSCLI_INSTALL_DIR` antes de ejecutar el instalador.

### Actualizar

**Si tienes la v0.2.2 o una anterior**, cierra WhatsCLI y repite el [comando de instalación de tu sistema](#instalación-rápida). Esas versiones aún no incluyen el actualizador. Comprueba qué versión tienes con `whatscli --version`.

Una vez instalado el actualizador, cierra las demás sesiones de WhatsCLI y ejecuta el siguiente comando.

```sh
whatscli --update
```

También puedes escribir `whatscli update`. WhatsCLI consulta la última versión estable y solo descarga el paquete si hay una más reciente. Verifica la suma SHA-256 y comprueba que el ejecutable arranca y devuelve la versión esperada antes de sustituir el anterior en su misma carpeta. El actualizador no abre el historial ni pide la clave del perfil.

- `whatscli update --check` consulta si hay una versión nueva sin instalar nada. Puedes usarlo con la interfaz abierta.
- `whatscli update --version v0.2.3` elige una versión concreta. También admite versiones preliminares y anteriores. Antes de volver atrás, comprueba que esa versión pueda abrir tu perfil.
- `whatscli update --help` muestra todas las opciones. WhatsCLI solo busca actualizaciones cuando se lo pides.

## Empezar

**Si vienes de v0.2.1 o anterior**, cierra las demás instancias de WhatsCLI antes de abrir tu perfil con v0.2.2 o posterior. La primera apertura actualiza la base cifrada y conserva el historial. Después, las versiones anteriores a v0.2.2 ya no podrán abrir ese perfil. Puedes probar `whatscli --demo` sin modificarlo.

Si ya tienes el ejecutable, abre una terminal y prueba la demo. En Windows puedes usar PowerShell o CMD dentro de Windows Terminal. Si estás en la carpeta del ejecutable y aún no está instalado, usa `.\whatscli.exe --demo`. Las conversaciones son ficticias, los envíos se simulan y los datos de la demo se descartan al cerrar.

```sh
whatscli --demo
```

Abre el chat de Clara y pulsa **F2** para ver la foto y el sticker de ejemplo. **F4** abre el corazón, la imagen más reciente. Pulsa **←** para ver la foto del faro y **Esc** para volver al chat. Con gráficos o en el visor de escritorio, pulsa **1** para verla al 100 % y **0** para volver a encuadrarla. **F1** muestra los atajos y el estado de los ajustes de pantalla.

Para utilizar tu cuenta, abre `whatscli` en una terminal interactiva. En el móvil, entra en **WhatsApp → Dispositivos vinculados → Vincular un dispositivo** y escanea el QR. No lo compartas. Si no cabe, reduce el zoom o amplía la ventana hasta el tamaño que indica la aplicación.

Deja abierta la sesión durante la primera sincronización. WhatsApp decide cuánto historial entrega. Puedes salir con **Ctrl+C** desde el chat cuando no haya una selección ni una foto ampliada y volver con `whatscli`. El cliente recuperará la sesión mientras siga vinculada y puedas desbloquear el perfil. Si WhatsApp la revoca, tendrás que volver a escanear el QR.

**Cada equipo se vincula por separado**. Para usar la misma cuenta en Linux y en Windows, escanea el QR una vez en cada equipo. Evita copiar la base o sincronizar la carpeta del perfil entre ordenadores.

La clave se guarda en el llavero del sistema, que en Windows es el Administrador de credenciales. Si no está disponible, WhatsCLI te permite crear una frase de paso. En ese caso tendrás que escribirla al abrir el perfil. Consulta [cómo se protegen y eliminan los datos](SECURITY.md).

## Compilar desde el código fuente

### Windows 11 x64

El ejecutable `whatscli.exe` funciona de forma nativa, sin WSL. Para **usar el ejecutable** basta con Windows. Lleva SQLCipher y OpenSSL integrados.

Para **compilar desde el código fuente**, instala [Go para Windows x64](https://go.dev/dl/) (versión recomendada 1.27.5), Git y [MSYS2](https://www.msys2.org/). En la terminal **MSYS2 UCRT64** instala el compilador y OpenSSL del mismo entorno.

```sh
pacman -S --needed mingw-w64-ucrt-x86_64-gcc mingw-w64-ucrt-x86_64-openssl
```

En PowerShell, ejecuta los siguientes comandos. Si ya tienes el repositorio, empieza en su carpeta y omite las dos primeras líneas.

```powershell
git clone https://github.com/XelaJr/WhatsCLI.git
Set-Location WhatsCLI
.\scripts\windows.ps1 install
whatscli --demo
```

El [script de PowerShell](scripts/windows.ps1) instala el programa en `%LOCALAPPDATA%\Programs\WhatsCLI` y añade esa carpeta al PATH del usuario. Si tenías otra terminal abierta, vuelve a abrirla. Puedes ejecutar el programa directamente con `& "$env:LOCALAPPDATA\Programs\WhatsCLI\whatscli.exe" --demo`.

- Para crear solo `bin\whatscli.exe`, usa `.\scripts\windows.ps1 build`.
- Para elegir el destino sin modificar el PATH, usa `.\scripts\windows.ps1 install -BinDir 'C:\ruta\elegida' -NoPath`.
- Para actualizar, cierra las sesiones del programa, ejecuta `git pull --ff-only` en la carpeta del repositorio y repite la instalación.

El script reconoce Go en `.tools\go` y UCRT64 en `.tools\ucrt64`, `.tools\msys64\ucrt64` o `C:\msys64\ucrt64`. Para otras ubicaciones, incluye las carpetas `bin` en el PATH de la terminal. El [controlador SQLCipher](https://github.com/omnilium/go-sqlcipher/tree/v0.3.0) no ofrece soporte oficial para Windows. WhatsCLI comprueba esta combinación con [pruebas nativas](docs/pruebas.md).

### Linux y macOS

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
| Ctrl+R | Elegir un mensaje con ↑ ↓. Ctrl+C lo copia e Intro prepara una respuesta |
| Ctrl+V o Mayús+Ins | Pegar texto en el campo activo o una foto en el borrador |
| F5 | Pegar solo una imagen, incluso si la terminal intercepta Ctrl+V |
| Ctrl+D | Quitar la última foto del borrador |
| Ctrl+U | Vaciar el campo, incluidas las fotos del borrador |
| Mayús+flechas o Mayús+Inicio/Fin | Seleccionar texto en el campo activo |
| Ctrl+Mayús+← o → | Ampliar la selección por palabras |
| Ctrl+A | Seleccionar todo el campo. Inicio mueve el cursor al principio |
| Arrastrar con el ratón | Seleccionar texto del campo o de uno o varios mensajes |
| Ctrl+C o Ctrl+Ins | Copiar la selección o la foto ampliada. Esc vuelve al chat |
| Ctrl+J | Insertar un salto de línea |
| Intro mientras escribes | Enviar al destinatario visible |
| Ctrl+P | Ocultar o volver a mostrar el contenido |
| F1 | Consultar los atajos, los ajustes de pantalla y el identificador de destino |
| F2 | Mostrar u ocultar fotos y stickers, incluidas las miniaturas del borrador |
| F3 | Activar o desactivar la ocultación automática al perder el foco |
| F4 | Abrir la última imagen visible. Usa ← → o la rueda para cambiar y Esc para volver |
| Clic en una foto o sticker | Abrir directamente esa imagen |
| 1 / 0 en el visor | Ver al 100 % o ajustar a la ventana. Al 100 %, usa las flechas para moverte por la imagen |
| V en Sixel o iTerm2 | Abrir la imagen ampliada en una ventana de WhatsCLI si hay escritorio local |
| Ctrl+C sin selección ni visor | Cerrar y descartar los borradores |

Al abrir un chat se actualiza el contador local. Las consultas JSON y MCP no lo modifican. Usa `NO_COLOR=1 whatscli` si prefieres los colores de tu terminal.

### Copiar y pegar

#### Imágenes

Copia una captura de pantalla o usa **Copiar imagen** en otra aplicación. Abre un chat en la ventana principal de WhatsCLI y pulsa **Ctrl+V**. Aparece `[image]` en el borrador. Con **F2** activado también verás la miniatura. Si tu terminal intercepta Ctrl+V, pulsa **F5**. El pegado de la propia terminal suele entregar únicamente texto.

Puedes pegar hasta cuatro imágenes. **Intro** las envía en orden, como fotos separadas. El texto y la respuesta a otro mensaje acompañan a la primera. Para quitar la última foto, pulsa **Ctrl+D** o sitúa el cursor al principio del texto y pulsa **Retroceso**. **Ctrl+U** borra las fotos y el texto. Escribir `[image]` a mano siempre envía texto. Si falla el envío, se conservan las fotos pendientes en el borrador o se recuperan con **Ctrl+Y** si ya estabas escribiendo otro mensaje.

Para copiar una foto o un sticker del chat, activa **F2**, abre la imagen con **F4** o un clic y pulsa **Ctrl+C**. También puedes elegir el mensaje con **Ctrl+R** y las flechas y pulsar **Ctrl+C**. Se copia la imagen completa como PNG. Si hace falta se descarga el original. Para copiar solo el texto, selecciona el pie de foto. Con F2 desactivado se copia el texto del mensaje.

WhatsCLI admite el portapapeles de Windows y macOS, `wl-clipboard` en Wayland, `xclip` o acceso directo en X11 y PowerShell en WSL. Por SSH, Mosh o sin portapapeles gráfico, puedes copiar una imagen del chat y pegarla una vez con **F5** en otro borrador de la misma ventana. Espera al aviso antes de cambiar de chat. El portapapeles de texto de la terminal (OSC 52) sigue disponible con Ctrl+V.

Se admiten imágenes PNG, JPEG, WebP y BMP compatibles de hasta 50 MiB, 8192 píxeles por lado y 12 582 912 píxeles en total. Los borradores comparten un límite de 32 MiB para fotos y miniaturas. Las fotos se envían en JPEG, hasta 4096 píxeles por lado y 8 MiB, con fondo blanco para las transparencias. De los stickers animados se copia el primer fotograma. Las rutas de archivo y las URL se pegan como texto.

#### Texto

Abre un chat y pulsa **Ctrl+V**. El texto se inserta en el cursor o sustituye la selección. Puedes revisar las líneas y editar el borrador antes de enviarlo con **Intro**. Si al pegar se superan los 16 KiB, el borrador queda intacto. En las búsquedas se admiten hasta 256 bytes y los saltos de línea se convierten en espacios.

Haz **doble clic** para seleccionar una palabra o **triple clic** para seleccionar el campo o el mensaje entero. Al arrastrar más allá del borde puedes recorrer el borrador o la página actual del historial. **Ctrl+C** copia el texto con sus saltos de línea originales, sin añadir la hora, el remitente ni los cortes por el ancho de la pantalla. También puedes usar **Ctrl+R**, **↑ ↓** y **Ctrl+C** para copiar un mensaje sin ratón, incluso en modo de solo lectura.

En Windows y macOS se usa el portapapeles del sistema. En Linux, WhatsCLI admite `wl-clipboard` en Wayland y `xclip`, `xsel` o acceso directo en X11. En WSL también puede usar PowerShell. En SSH o Mosh, o si no se puede acceder al escritorio, WhatsCLI solicita el portapapeles a la terminal mediante OSC 52.

Algunas terminales reservan los atajos o bloquean la lectura del portapapeles. Para pegar texto, si **Ctrl+V** no llega a WhatsCLI o la terminal rechaza la petición, usa su acción **Pegar**, normalmente **Ctrl+Mayús+V** o **⌘V**. Para pegar varias líneas de forma segura, la terminal debe marcarlas como un bloque de pegado (`bracketed paste`). Si la terminal bloquea la copia, usa su selección nativa, normalmente manteniendo **Mayús** al arrastrar.

### Fotos y privacidad

Cada perfil empieza con **las imágenes ocultas y la ocultación automática activada**. Puedes cambiar ambos ajustes también desde la ayuda de F1. La ventana principal los recuerda en el perfil cifrado. La demo descarta los cambios al salir.

**F2** muestra u oculta las imágenes y conserva tu posición en la conversación. Al desplazarte, las fotos y los stickers se cargan automáticamente cuando entran en pantalla. WhatsCLI muestra primero la miniatura del mensaje. Si falta o está dañada, puede descargar el archivo de WhatsApp para generar la vista previa.

En terminales con gráficos, si la miniatura es demasiado pequeña para el espacio que ocupa, WhatsCLI descarga el archivo y mejora la imagen en el chat sin que pulses ninguna tecla. Esto consume datos. Si la imagen sale de pantalla, se cancela la carga pendiente. Si falla la descarga, se conserva la miniatura y se vuelve a intentar cuando la imagen reaparece. También puedes pulsar **Ctrl+L**. En `--offline` solo se muestran las miniaturas locales.

Las versiones anteriores solo guardaban la etiqueta y el pie de foto. Con **F2** activado, si faltan tanto la miniatura como los datos de descarga, deja el mensaje a la vista un momento. WhatsCLI consulta automáticamente a tu **propio móvil** por esos mensajes concretos. Tus contactos no reciben nada. Se necesita conexión y la ventana debe estar activa. Si el móvil devuelve los datos, se guardan en el perfil cifrado y la imagen se carga en el chat.

**Consultando móvil…** indica que la búsqueda está en curso. **Sin copia** significa que el móvil no devolvió datos utilizables. **Móvil sin respuesta** indica que no se pudo completar la consulta. Comprueba la conexión del móvil y pulsa **Ctrl+L** para reintentar sin esperar. La recuperación depende de lo que WhatsApp y tu teléfono aún conserven.

**F4** abre la imagen visible más reciente. Si estás eligiendo una imagen para responder con **Ctrl+R**, abre la seleccionada. También puedes hacer clic en una foto. WhatsCLI solicita el archivo completo si hace falta y muestra sus dimensiones. La resolución es la del archivo que entregó WhatsApp, que puede haber comprimido la foto. Si solo hay una miniatura, el visor lo indica. Los stickers WebP animados muestran el primer fotograma.

#### Cómo se verá en tu terminal

| Entorno | Al activar F2 y ampliar con F4 |
|---|---|
| PowerShell o CMD en [Windows Terminal con Sixel](https://devblogs.microsoft.com/commandline/windows-terminal-preview-1-22-release/) | Fotos dentro del chat. **1** abre la vista al 100 % en una ventana de WhatsCLI para respetar los píxeles físicos incluso con escalado de Windows. **V** abre la foto ajustada y a todo color. |
| [iTerm2 en macOS](https://iterm2.com/documentation-images.html) | Fotos dentro del chat. WhatsCLI consulta la escala de la pantalla Retina. **V** abre también el visor de escritorio. |
| Kitty, Ghostty y WezTerm | Fotos y ampliación dentro de la terminal con el protocolo gráfico de Kitty. |
| Konsole 23.04 o posterior | Imágenes PNG a todo color en el chat y en el visor. |
| Otras terminales que anuncian Sixel | Fotos dentro del chat. Sixel usa una paleta limitada. En un escritorio local, **V** permite ver todos los colores. |
| Consola clásica de Windows, Terminal de macOS u otra terminal sin gráficos | Miniaturas con caracteres. **F4** abre el archivo completo en una ventana de WhatsCLI en Windows, macOS y Linux con X11 o XWayland. |
| Sin entorno gráfico local o con SSH | Se aprovechan los gráficos de la terminal si están disponibles. Si solo admite texto, **1** permite explorar el detalle del archivo con bloques o caracteres. |

Con gráficos, la foto se ajusta al espacio disponible. **1** muestra el detalle al 100 %, las **flechas** desplazan el encuadre y **0** vuelve a ajustar. En la vista ajustada, **←** y **→** cambian de imagen. **RePág** y **AvPág** funcionan con cualquier nivel de zoom. **Esc** vuelve al chat. La ventana de WhatsCLI se cierra al perder el foco y no guarda la foto en disco.

La detección es automática. Si usas un multiplexor como tmux o screen, se elige la vista de texto con visor local. Para cambiar el modo puedes definir `WHATSCLI_GRAPHICS` antes de iniciar WhatsCLI. Usa `window` para abrir siempre la ventana al ampliar, `text` para impedir que se abra o `auto` para recuperar la detección. Las opciones `kitty`, `iterm` y `sixel` fuerzan un protocolo y requieren una terminal compatible. Con `NO_COLOR` activo se usan caracteres sin ventana de escritorio.

**F3** decide si la conversación se oculta al cambiar de ventana o pestaña en las terminales que notifican el foco. Si desactivas esa protección, verás «Visible sin foco». El QR de vinculación siempre se oculta al perder el foco. **Ctrl+P** permite ocultar la pantalla manualmente en cualquier momento y hace falta volver a pulsarlo para recuperarla. Para dejar el ordenador, bloquéalo.

En una ventana conectada a otra instancia mediante una sesión compartida, F3 se aplica solo a esa ventana. Las imágenes se ven exclusivamente en la interfaz que abre el perfil.

## Comandos

```sh
whatscli login
whatscli status --json
whatscli chats --filter unread
whatscli chats -q "Clara" --json
whatscli search "billetes" --sync
whatscli --offline
whatscli update --check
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

En Windows PowerShell 5.1, usa UTF-8 para conservar los acentos al pasar texto por tuberías. El ejemplo solo muestra la vista previa en la demo.

```powershell
$OutputEncoding = [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
'Nos vemos el sábado' | whatscli --demo send --to '12025550101@s.whatsapp.net' --stdin --json
```

## Agentes de IA

Puedes usar la CLI con `--json` o iniciar un servidor MCP por entrada y salida estándar. El siguiente ejemplo habilita la lectura de un único chat ficticio.

```sh
whatscli --demo mcp --allow-chat 12025550101@s.whatsapp.net
```

MCP ofrece `status`, `list_chats`, `read_messages` y `search_messages`. Solo anuncia `send_text` cuando el propietario habilita `--allow-send` con destinatarios concretos. Para trabajar a la vez con la interfaz y un agente, inicia primero `whatscli --share` para lectura, o `whatscli --share-send` para lectura y escritura. Esto da acceso a otros procesos del mismo usuario del sistema. Lee la [guía de integración y permisos](docs/agentes.md) antes de usar datos reales.

## Alcance

Se pueden leer, buscar, enviar y responder mensajes de texto en conversaciones individuales y de grupo ya sincronizadas. La ventana principal permite ver fotos y stickers y enviar imágenes desde el portapapeles. No incluye llamadas, reproducción de audio o vídeo, envío de documentos ni creación de grupos. Los mensajes de una sola visualización se dejan para el móvil.

Para desvincular este dispositivo y retirar los datos locales usa `whatscli logout --confirm`. Si perdiste el acceso al perfil, retira primero el dispositivo desde el móvil y consulta [la recuperación de un perfil](SECURITY.md#recuperación-y-borrado).

## Desarrollo

En Windows usa `.\scripts\windows.ps1 check` con Python 3 disponible como `python.exe`. En Linux y macOS usa los siguientes objetivos de Make.

```sh
make check
make audit
make bench
make bench-cli
```

`make check` verifica módulos, ejecuta `go vet` y las pruebas con detector de carreras. Después prueba la terminal, la CLI y MCP con datos ficticios. Este último paso usa Python 3 sin paquetes adicionales. `make audit` consulta la base de vulnerabilidades de Go. Los [resultados y las condiciones de las pruebas](docs/pruebas.md) separan los tiempos del almacén, la interfaz y los procesos completos.

### Publicación de versiones

Cada envío o fusión en `main` inicia el [flujo de publicación](.github/workflows/release.yml). Los cambios de un mismo envío se publican juntos. GitHub Actions comprueba los cinco binarios y prepara los paquetes, las fuentes y las sumas SHA-256. Si alguna comprobación falla, el instalador sigue ofreciendo la última versión publicada.

Las publicaciones se procesan en cola. El número de parche aumenta automáticamente a partir de `v0.2.0`. Las etiquetas estables como `v0.3.0` permiten iniciar una serie nueva. Las versiones preliminares como `v0.3.0-rc.1` quedan fuera de la instalación predeterminada. El botón **Run workflow** genera paquetes de prueba sin publicar versiones.

## Licencia

Copyright © 2026 [XelaJr](https://github.com/XelaJr). WhatsCLI se distribuye bajo la [Licencia Pública General de GNU, versión 3](LICENSE) (`GPL-3.0-only`), sin garantía en la medida permitida por la ley.

El comando `whatscli license` muestra la licencia y los [avisos de terceros](THIRD_PARTY_NOTICES.md) sin abrir el perfil ni conectarte a WhatsApp. Si usas v0.1.0, consulta los dos documentos en [su página de descarga](https://github.com/XelaJr/WhatsCLI/releases/tag/v0.1.0).

En [GitHub Releases](https://github.com/XelaJr/WhatsCLI/releases), descarga `whatscli_<versión>_source.tar.gz` para obtener el código, los scripts de compilación y los paquetes de Go de esa versión, incluido SQLCipher. Con los requisitos de compilación de tu sistema ya instalados, ejecuta `go build -mod=vendor ./cmd/whatscli` en la carpeta descomprimida para usar esas fuentes locales. El archivo `SOURCES.md` de cada publicación indica dónde obtener OpenSSL para cada plataforma.

Al actualizar dependencias, ejecuta `python3 scripts/notices.py` desde la raíz y revisa los cambios en los avisos. La opción `--check` comprueba que estén al día sin modificarlos.
