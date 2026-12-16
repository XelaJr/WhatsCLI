# Pruebas y rendimiento

Las pruebas normales trabajan con datos ficticios. No necesitan una cuenta, un teléfono ni credenciales de WhatsApp. La primera compilación descarga los módulos de Go y la auditoría consulta la base de vulnerabilidades de Go.

## Comprobar una instalación

### Windows 11 x64

En PowerShell, desde la raíz del proyecto y con [las herramientas de compilación](../README.md#windows-11-x64) y Python 3.8 o posterior disponibles, ejecuta la comprobación completa.

```powershell
.\scripts\windows.ps1 check
```

El script comprueba los módulos, ejecuta `go vet` y las pruebas de Go con el detector de carreras en orden aleatorio. A continuación genera `bin\whatscli.exe`, inspecciona las DLL que importa y ejecuta [las pruebas de CLI y MCP](../scripts/smoke.py) y [la prueba de consola de Windows](../scripts/smoke_windows.py). La prueba de [ConPTY](https://learn.microsoft.com/en-us/windows/console/creating-a-pseudoconsole-session) usa la demo y cancela la creación de un perfil temporal antes de confirmar la frase de paso.

La combinación de referencia para Windows 11 x64 es PowerShell 5.1, Go 1.27.5, GCC 16.2.0 de MSYS2 UCRT64, OpenSSL 4.1.1 estático, SQLCipher 4.14.0 y Python 3.14.3. Para ejecutar el binario instalado no hacen falta estas herramientas.

Para comprobar también el Administrador de credenciales local, activa la prueba opcional solo durante la comprobación. Crea una credencial sintética con un identificador aleatorio, vuelve a leerla y verifica que se elimina. No enumera las demás credenciales.

```powershell
$env:WHATSCLI_TEST_CREDENTIAL_MANAGER = '1'
try { .\scripts\windows.ps1 check }
finally { Remove-Item Env:WHATSCLI_TEST_CREDENTIAL_MANAGER }
```

Si la cuenta no puede crear enlaces simbólicos en Windows, solo se omiten los casos que requieren ese privilegio. Las pruebas de permisos, enlaces físicos y uniones de directorios NTFS se ejecutan sin activar el modo de desarrollador.

### Linux y macOS

```sh
make check
make audit
make bench
make bench-cli
```

- `make check` comprueba la integridad de los módulos, el estado de `go.mod` y `go.sum`, ejecuta `go vet` y las pruebas con el detector de carreras en orden aleatorio. Al final compila el ejecutable y prueba [la CLI y MCP](../scripts/smoke.py) y [la interfaz en una pseudoterminal](../scripts/smoke_tui.py) con Python 3.
- `make audit` usa `govulncheck` para comprobar las rutas de Go afectadas por vulnerabilidades conocidas. Mantén actualizadas también las bibliotecas nativas, incluido OpenSSL. El análisis de Go no las cubre.
- `make bench` mide las operaciones del almacén cifrado, la pantalla simulada y la conversión de mensajes del historial.
- `make bench-cli` mide procesos completos y llamadas MCP a través de tuberías usando [un cliente Python](../scripts/bench_cli.py). Cada respuesta se comprueba antes de aceptar la medición.

Para ampliar la comprobación, ejecuta las pruebas con datos generados y repite las de concurrencia.

```sh
go test ./internal/store -run '^$' -fuzz '^FuzzSearch$' -fuzztime=30s
go test ./internal/tui -run '^$' -fuzz '^FuzzEditor$' -fuzztime=30s
go test ./internal/tui -run '^$' -fuzz '^FuzzSelection$' -fuzztime=30s
go test ./internal/tui -run '^$' -fuzz '^FuzzDecodePreview$' -fuzztime=30s
go test -race -shuffle=on -count=3 ./...
```

### Copiar y pegar

Las pruebas habituales usan un portapapeles simulado. La pseudoterminal de `make check` comprueba las secuencias reales de Ctrl+V, Ctrl+A, Ctrl+C, Mayús+flechas y arrastre del ratón, responde a OSC 52 y comprueba que una respuesta tardía se descarta al ocultar el chat. También copia una imagen de la demo desde el visor, vuelve al chat y la pega con F5. Comprueba que se muestra `[image]`, que el pie no aparece en el historial antes de pulsar Intro y que el mensaje final tiene tipo `image`.

Para probar el portapapeles del sistema, usa **solo un escritorio desechable**. La prueba opcional sobrescribe su contenido. Por ejemplo, en Linux con Xvfb y sin reenvío de escritorio puedes aislarla en un servidor X temporal.

```sh
env -u WAYLAND_DISPLAY -u WAYLAND_SOCKET -u WSL_DISTRO_NAME \
  xvfb-run -a -s '-screen 0 1280x720x24 -noreset' env WHATSCLI_TEST_DISPOSABLE_CLIPBOARD=1 \
  go test -count=1 -race ./internal/clipboard -run '^Test(DesktopClipboardRoundTrip|X11ClipboardInterop|X11ImageInterop)$'
```

Para revisar el flujo a mano, ejecuta `whatscli --demo` y abre un chat. Pega dos líneas con acentos y un emoji. Selecciona la última palabra con Mayús+flechas, cópiala y pégala al principio del borrador. Comprueba que solo se envía al pulsar Intro. Arrastra en ambos sentidos por varios mensajes y copia el texto en un editor. Debe conservar los saltos escritos y omitir las horas, los remitentes y los cortes por el ancho de la pantalla.

En el escritorio de prueba copia una captura, pégala con **Ctrl+V** en la demo y alterna **F2**. La etiqueta `[image]` debe permanecer con o sin miniatura. Añade una segunda imagen con **F5**, quítala con **Ctrl+D** y escribe un pie. Cambia de chat y vuelve para comprobar que solo el destinatario original conserva el borrador. Pulsa **Intro**, abre la foto enviada y cópiala con **Ctrl+C**. Pégala en un editor de imágenes y comprueba las dimensiones. Repite con el visor de ventana y en modo de texto con `NO_COLOR=1`.

### Actualización

Las pruebas automáticas de `whatscli update` usan un servidor local con publicaciones ficticias. Una copia del ejecutable de pruebas se sustituye mientras se ejecuta. También se comprueban las descargas interrumpidas o alteradas, los paquetes no válidos, el fallo de arranque, la falta de permisos y dos actualizaciones simultáneas. Con el perfil ocupado, `--check` debe funcionar y la instalación debe devolver `busy` sin sustituir el ejecutable.

Para probar una publicación real en Linux o macOS, compila el código actual con un número antiguo y usa un perfil temporal. El número simulado permite probar el cambio de versión aunque la v0.2.0 original carezca del comando.

```sh
(
  set -eu
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  export WHATSCLI_HOME="$tmp/perfil"
  go build -ldflags "-X main.version=0.2.0" -o "$tmp/whatscli" ./cmd/whatscli
  "$tmp/whatscli" update --check
  "$tmp/whatscli" --update
  "$tmp/whatscli" --version
)
```

### Fotos, stickers y foco

1. Ejecuta `whatscli --demo`, abre el chat de Clara y escribe un borrador. Al empezar se ven las etiquetas de foto y sticker.
2. Pulsa **F2**. Desplázate hacia arriba hasta que aparezca la primera foto de la conversación y vuelve con **Ctrl+Fin**. Con gráficos en la terminal, las miniaturas pequeñas ganan detalle automáticamente. Con el faro y el corazón visibles, pulsa **F4** y comprueba que se abre primero el corazón, la imagen más reciente. Pulsa **←** para ver el faro. La foto debe indicar **1536 × 1024**. En una terminal de texto con escritorio local se abre una ventana de WhatsCLI.
3. Reduce la ventana hasta que la foto aparezca ajustada. Pulsa **1**, recorre el faro con las flechas y vuelve al encuadre completo con **0**. Pasa al sticker con **→** y comprueba que se conserva la transparencia. Pulsa **Esc** para recuperar el borrador. También puedes abrir el sticker con un clic.
4. Con el visor abierto en una terminal que notifique el foco, cambia de ventana. Comprueba que se vacía la pantalla y que el chat reaparece al volver. Pulsa **F3** y repite la prueba. Ahora la imagen dentro de la terminal debe quedar visible. La ventana separada se cierra al perder el foco en ambos casos. **Ctrl+P** debe seguir ocultándolo todo hasta que vuelvas a pulsarlo.
5. Abre **F1** y cambia ambos ajustes sin cerrar la ayuda. Al volver al chat con las imágenes ocultas, verifica que se mantienen el texto y el borrador. Cierra la demo y comprueba que al volver a abrirla se restauran los valores iniciales.

Las pruebas con la base cifrada comprueban la migración de perfiles anteriores, la llegada posterior de datos de imagen, la persistencia de los dos ajustes y la eliminación de las vistas previas al retirar un mensaje o bloquear el chat. Las pruebas de la interfaz simulan descargas tardías, cambios de chat, redimensionado y modo monocromo. También reconstruyen los píxeles enviados a Kitty, Sixel e iTerm2, verifican que la imagen gana detalle sin desplazar el texto y comprueban que F4 reutiliza una descarga en curso. Al ocultar la pantalla se interrumpen las transferencias pendientes.

En Linux y macOS la prueba de pseudoterminal simula las respuestas de Sixel e iTerm2, incluidos los puntos y la escala Retina. En Windows, la [prueba de ConPTY](../scripts/smoke_windows.py) ejecuta la demo desde CMD y PowerShell en modo texto con la consola del sistema. Para preparar una publicación también se usa [ConPTY de Microsoft](https://www.nuget.org/packages/Microsoft.Windows.Console.ConPTY/1.25.261109001) con una suma SHA-256 fija. La prueba responde como Windows Terminal al iniciar la consola y comprueba que recibe una imagen Sixel con la detección automática. El paquete de prueba no se distribuye con WhatsCLI.

[La prueba de escritorio](../scripts/smoke_window.py) abre una imagen sintética, espera a que el controlador presente un fotograma y comprueba el cierre al desconectar la tubería. Se ejecuta en macOS y Windows al preparar una publicación.

Para comprobar la recuperación desde el móvil sin vincular una cuenta, ejecuta `go test -race ./internal/tui ./internal/wa -run 'Test(PhoneRecovery|RecoverVisibleMedia|RejectedPhoneCopies)'`. Se simulan respuestas para chats individuales y grupos, mensajes fuera de pantalla, copias no disponibles y cambios de privacidad durante la consulta. La demo normal no contacta con el móvil.

Para medir la escritura con las vistas previas ya cargadas se comparan las mismas pulsaciones en una pantalla simulada de 120 × 40. Esta prueba excluye el tiempo de descarga y decodificación.

```sh
go test ./internal/tui -run '^$' -bench '^BenchmarkTyping' -benchmem -count=5
```

<details>
<summary>Origen de las imágenes de prueba</summary>

La [foto](../internal/demo/media/faro-completo.jpg) y el [sticker](../internal/demo/media/corazon-completo.webp) se generaron con la herramienta integrada de generación de imágenes. La demo incluye además las miniaturas del [faro](../internal/demo/media/faro.jpg) y del [corazón](../internal/demo/media/corazon.webp) para reproducir la carga en dos pasos sin usar la red. Se usaron estas instrucciones.

> Foto horizontal 3:2 para la demo de un chat. Faro blanco de bandas rojas, grande y nítido en un acantilado verde sobre el mar azul turquesa, sol bajo en un cielo dorado. Fotografía natural de una excursión, composición sencilla que se reconozca en miniatura. Sin personas, texto ni marcas.

> Sticker cuadrado de chat. Un único corazón rojo vivo, redondeado y ligeramente inclinado con un pequeño brillo blanco a la izquierda y un borde blanco grueso. Forma simple, expresiva y legible a 16 píxeles. Sin texto ni sombra. Fondo realmente transparente.

</details>

## Medición local

Referencia del 14 de diciembre de 2026 en Linux x86-64, Intel Core i7-11700, Go 1.27.5. Son mediciones de una ejecución con la caché del sistema caliente. El rendimiento depende del equipo, el almacenamiento y la distribución de los mensajes.

### Almacén y pantalla

Se asignó `TMPDIR` a una carpeta en NVMe con Btrfs. Las lecturas usaron 50 000 mensajes repartidos entre 100 chats. Se cronometró cada operación después de generar los datos. El índice de búsqueda está dentro de la base SQLCipher.

| Operación | Tiempo medio |
|---|---:|
| Leer 50 mensajes de un chat | 0,204 ms |
| Listar 50 conversaciones | 0,237 ms |
| Buscar un prefijo con 100 coincidencias, primera página | 0,435 ms |
| Buscar un prefijo común dentro de un chat | 1,80 ms |
| Buscar un prefijo con 49 900 coincidencias en toda la base | 8,73 ms |
| Abrir y cerrar una base existente de 5 000 mensajes, con la clave ya disponible | 0,728 ms |
| Ajustar 100 mensajes al ancho de la pantalla | 0,137 ms |
| Actualizar la pantalla simulada de 120 × 40 al escribir | 0,298 ms |

La importación e indexación en lotes de 500 alcanzó 21 723 mensajes por segundo. Incluye la creación de registros sintéticos y su escritura local. La descarga, el descifrado de los bloques del móvil y la sincronización de contactos tienen costes adicionales.

### Cliente y procesos

La demo usó almacenamiento temporal en memoria. Para la CLI se descartaron dos lecturas de calentamiento. En MCP se descartaron diez lecturas posteriores a la negociación inicial. El percentil 95 indica el tiempo que no superó el 95 % de las lecturas.

| Lectura | Muestras | Mediana | Percentil 95 |
|---|---:|---:|---:|
| CLI independiente, 32 mensajes | 50 | 10,92 ms | 11,77 ms |
| CLI con un proceso `serve` abierto, 32 mensajes | 50 | 4,43 ms | 5,69 ms |
| MCP persistente, 20 mensajes | 500 | 0,53 ms | 0,97 ms |

La lectura independiente incluye crear, poblar y cerrar una base de demostración. La CLI compartida arranca un proceso en cada consulta y reutiliza el almacén del propietario. El tiempo de MCP incluye codificar la petición y leer y decodificar el JSON de respuesta. Ninguna de estas cifras mide el envío o la entrega a un teléfono.

## Qué se comprobó

- El almacén rechaza una clave incorrecta y conserva el historial, el índice de búsqueda y el estado de los envíos al reabrirse. Se comprueban los permisos, bloqueos y archivos auxiliares de la base. El ejecutable abre un perfil temporal con una frase sintética recibida por una tubería heredada, rechaza otra frase, vuelve a abrir la base con la original y elimina solo los datos de esa prueba.
- Con dispositivos y eventos simulados se comprueban la reapertura del dispositivo, la reanudación del historial interrumpido, las desconexiones, las restricciones de chats, las citas, la caducidad y la reutilización de claves de envío.
- La prueba de integración inicia el binario, consulta JSON y verifica la lectura y el envío simulado por MCP y por el canal local del sistema. También comprueba el rechazo de operaciones sin permiso.
- En una pseudoterminal se comprueban el pegado de varias líneas, el envío explícito, las vistas previas, el cambio de foco y la ocultación manual. Se verifica que las teclas recibidas sin foco no envíen mensajes.
- En Linux se comprueba que la espera de un llavero sin respuesta respeta el tiempo límite del comando. En una sesión de escritorio aislada también se verificaron la recuperación de una clave desde el llavero y la cancelación de la frase de paso.
- Para comprobar el acceso a la red se generó un QR real en una terminal de prueba y se verificó su legibilidad en memoria. Se canceló el proceso sin vincular un teléfono. Esta comprobación queda fuera de las pruebas automáticas.

La vinculación completa, el historial y la entrega real entre teléfonos necesitan una cuenta autorizada. Para probarlos en privado, vincula el móvil, deja que finalice la primera sincronización, comprueba los chats y vuelve a abrir la aplicación. Deberías recuperar la sesión sin un segundo QR. Puedes usar tu conversación contigo mismo para comprobar el envío de texto y las respuestas.
