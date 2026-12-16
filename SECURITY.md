# Seguridad y privacidad

WhatsCLI es un cliente personal no oficial. Un dispositivo vinculado recibe mensajes y material criptográfico de tu cuenta. Instálalo solo en un ordenador de confianza. Las [condiciones de WhatsApp para el EEE](https://www.whatsapp.com/legal/terms-of-service-eea) contemplan restricciones y suspensiones por usos no autorizados. No hay garantía de compatibilidad futura.

## Qué se guarda

- Las claves del dispositivo, los datos necesarios para la conexión, los nombres, el índice de texto y los mensajes recuperados comparten una base [SQLCipher](https://github.com/sqlcipher/sqlcipher). Se comprueba el cifrado en cada conexión. La aplicación rechaza una base sin la configuración requerida.
- En Linux y macOS, el perfil tiene permisos `0700` y los archivos de sesión usan `0600`. La carpeta predeterminada es `$XDG_DATA_HOME/whatscli` o `~/.local/share/whatscli` en Linux y `~/Library/Application Support/WhatsCLI` en macOS.
- En Windows, el perfil se crea en `%LOCALAPPDATA%\WhatsCLI\profile`. La [lista de control de acceso](https://learn.microsoft.com/en-us/windows/win32/secauthz/ace-inheritance-rules) de la carpeta nueva concede permisos al usuario y a SYSTEM y los transmite a los archivos. En carpetas existentes también se admiten permisos del grupo local de administradores. Se comprueba el propietario y se rechazan permisos concedidos a otros usuarios, enlaces y puntos de reanálisis en el perfil y sus archivos sensibles. Usa un disco local fijo con permisos persistentes, como NTFS.
- Puedes elegir otra carpeta con `--data-dir` o `WHATSCLI_HOME`. Usa un directorio dedicado por cuenta y equipo, fuera de carpetas compartidas o sincronizadas. Deja que WhatsCLI lo cree. Si los permisos existentes son inseguros, el programa se detiene sin modificarlos.
- Un bloqueo impide abrir dos conexiones con el mismo perfil. En Unix se bloquea el directorio. En Windows se usa un archivo exclusivo `.whatscli.lock` que el sistema elimina al cerrar el proceso. No borres ese archivo mientras WhatsCLI se esté ejecutando.
- El archivo `vault` guarda la versión del método y un identificador aleatorio o una sal. La clave aleatoria de 256 bits se guarda en el llavero del sistema mediante [go-keyring](https://github.com/zalando/go-keyring). Para abrir el perfil hacen falta el identificador, la base y el acceso al mismo llavero.
- Para evitar el llavero, inicia el perfil por primera vez con `whatscli --passphrase`. Se deriva la clave con Argon2id y una sal aleatoria de 16 bytes, 64 MiB, tres pasadas y cuatro vías, siguiendo la [segunda configuración recomendada de RFC 9106](https://www.rfc-editor.org/rfc/rfc9106.html#section-4). Elige varias palabras aleatorias y conserva la frase en un gestor de contraseñas. No se guarda la frase. Perderla impide recuperar la copia local.
- Un programa puede entregar la frase con `--passphrase-fd N` a través de una tubería privada o un archivo regular propio con permisos restringidos. En Unix usa un descriptor desde 3. En Windows usa el valor decimal del `HANDLE` heredado del proceso padre, distinto de las entradas y salidas estándar. Para uso interactivo basta con `--passphrase`. Evita poner la frase en argumentos, variables de entorno, scripts o historial del shell. No guardes un archivo de contraseña junto al perfil.
- El QR se genera y se dibuja en la terminal. No se devuelve por JSON, MCP ni el canal compartido. Cualquiera que pueda ver tu terminal, una captura o una grabación podría verlo mientras está activo.

## Datos de los chats

Se guardan el texto y los metadatos necesarios para identificar el remitente, responder, buscar, ordenar y mostrar los recibos. Las importaciones de historial procedentes del móvil requieren descargas. Sus referencias pendientes se guardan cifradas para poder reanudar la importación.

Para fotos y stickers, el perfil cifrado conserva la miniatura recibida con el mensaje (hasta 64 KiB) y, cuando están disponibles, los datos necesarios para solicitar el archivo a WhatsApp y comprobarlo. Esto permite activar las vistas previas más tarde. **Con F2 desactivado no se solicitan imágenes del historial ni se muestran sus píxeles.** Desactivar F2 cierra el visor, cancela la carga y limpia las vistas previas de la interfaz. Los datos del perfil se conservan.

Al activar F2 solo se cargan imágenes que aparecen en la parte visible del historial. WhatsCLI puede descargar el archivo de WhatsApp si la miniatura falta, está dañada o resulta demasiado pequeña para mostrarla con nitidez en una terminal gráfica. Al salir de pantalla se cancela la carga pendiente. En cualquier terminal, abrir una imagen con F4 o un clic solicita el archivo completo si hace falta. Se admiten archivos de hasta 8 MiB, con un máximo de 8192 píxeles por lado y 12 582 912 píxeles en total.

Si faltan tanto la miniatura como la referencia de descarga, la terminal activa puede consultar a tu móvil principal por hasta ocho mensajes visibles del mismo chat a la vez. Es una solicitud técnica entre tus dispositivos. No se envían mensajes a los contactos ni se solicitan páginas de historial. Al desactivar F2 o salir del chat, se cancela la espera y se descartan las respuestas tardías. Una consulta que ya salió del equipo puede llegar al móvil. WhatsCLI verifica los identificadores, el remitente, el tipo, la fecha y la caducidad antes de asociar los datos al mensaje local. La respuesta no crea mensajes ni cambia el texto, el orden o los contadores.

WhatsCLI procesa las descargas en memoria. La interfaz puede reutilizar hasta 8 MiB de archivos que necesitó para generar miniaturas de la página actual. Mientras F2 esté activo, también puede conservar miniaturas reducidas al cambiar de chat. Al ocultar la pantalla o desactivar las imágenes se vacía esa caché. Al cerrar el visor se descarta la imagen ampliada. WhatsCLI recodifica los píxeles para Kitty, iTerm2 o Sixel sin enviar los metadatos originales. No escribe el archivo descargado en disco. Las imágenes y los datos de descarga quedan fuera del canal compartido, JSON y MCP. Las descripciones siguen siendo texto del mensaje.

Al ampliar una imagen en un escritorio local, WhatsCLI puede abrir su propia ventana. Se ejecuta otra copia del mismo programa que recibe únicamente las dimensiones, el modo de zoom y los píxeles por una tubería privada. La ventana no necesita el perfil, un visor de terceros ni un servidor web. Se cierra al perder el foco, al ocultar el contenido, al detectar que el mensaje ha dejado de estar disponible o al terminar el proceso principal. Para evitar que se abra, usa `WHATSCLI_GRAPHICS=text`. Las sesiones identificadas como SSH o Mosh no abren ventanas de escritorio.

El perfil guarda también el ajuste de privacidad de F3. Por defecto, la conversación se oculta al perder el foco si la terminal comunica ese cambio. Si desactivas la ocultación, cualquiera que vea la ventana podrá leerla y ver las imágenes ya cargadas. El QR mantiene la protección. Ctrl+P oculta la pantalla de forma manual en ambos modos. Estas medidas no bloquean la sesión del sistema ni impiden que una terminal grabe su contenido.

WhatsCLI solo accede al portapapeles al pedir una copia o un pegado. Seleccionar texto no lo copia. El QR queda fuera de la selección. Con F2 activo, copiar una foto o un sticker solicita el archivo completo si hace falta y comprueba el mensaje antes de entregar la imagen al escritorio. El texto y las imágenes pueden permanecer en el portapapeles del sistema o en su historial después de cerrar WhatsCLI, ocultar la pantalla o caducar el mensaje. Otras aplicaciones pueden leerlos.

Al pegar en el borrador, WhatsCLI da prioridad a la imagen si el escritorio también ofrece texto. Valida sus dimensiones y la convierte en memoria a JPEG sin los metadatos originales. Esta preparación se hace incluso con F2 desactivado. No abre rutas del portapapeles ni descarga URL pegadas. Los borradores se conservan en memoria por conversación. Solo al pulsar Intro se guarda la miniatura en el índice cifrado y se inicia la subida. La miniatura puede quedar en el historial si el envío falla. Antes de enviar el mensaje con la clave de la imagen se vuelve a comprobar la conversación y se guarda la referencia de descarga. En la demo el índice cifrado temporal conserva el JPEG para simular la descarga. El envío de imágenes está excluido de la sesión compartida, JSON y MCP.

Sin portapapeles gráfico, la copia de imagen permanece en memoria dentro de esa ventana hasta pegarla con F5, hacer otra copia, desactivar F2, ocultar la conversación o cerrar la sesión. Las fotos ya pegadas siguen en su borrador al ocultar la pantalla. Ctrl+U vacía el borrador activo.

En sesiones identificadas como SSH o Mosh se solicita el portapapeles de la terminal con OSC 52. La terminal decide si permite leer o escribir y puede pedir confirmación. Al pegar en una sesión remota se transmite el texto al equipo donde se ejecuta WhatsCLI. Se descartan las respuestas de pegado sin petición activa y se cancela la petición al ocultar la pantalla o cuando la terminal avisa de que se ha perdido el foco.

Los mensajes de una sola visualización se representan mediante un aviso. Los temporales con caducidad conocida se filtran al vencer y se purgan. Si el cliente detecta que son temporales y desconoce el plazo, oculta su contenido. Se retienen identificadores mínimos para evitar duplicados, reaparición de mensajes vencidos y reutilización de claves de envío.

Los bloqueos de chat y los indicadores de privacidad avanzada que recibe el cliente retiran el contenido de esos chats del índice. Las ediciones y eliminaciones se aplican al recibirlas. Los cambios del móvil pueden llegar tarde, en especial durante la primera sincronización. Una consulta sin conexión solo refleja lo que el equipo conocía cuando estuvo en línea. El borrado local no garantiza la eliminación forense en un SSD ni afecta a copias de seguridad.

La interfaz actualiza el contador local de no leídos. No solicita enviar confirmaciones de lectura ni publicar la presencia en línea. El protocolo multidispositivo necesita enviar confirmaciones técnicas de recepción y sincronización. El uso del cliente puede ser visible en los dispositivos vinculados, la red y los registros del sistema.

## Quién puede acceder

El cifrado en reposo protege los archivos si se copian sin la clave. Cuando la aplicación se ejecuta, los datos descifrados están en memoria. Quien controle tu cuenta del sistema, el llavero desbloqueado o el equipo puede tener acceso. Una cuenta administrativa, software de gestión del equipo o programas maliciosos quedan fuera de esta protección.

La ejecución normal no abre un puerto de escucha. `--share` y `serve` habilitan acceso a todas las conversaciones disponibles para procesos del mismo usuario. Se usa un socket privado en Unix y una [tubería con nombre](https://learn.microsoft.com/en-us/windows/win32/ipc/named-pipe-security-and-access-rights) local en Windows. En ambos extremos se comprueba la identidad del usuario y cada cliente queda ligado a una instancia del servidor. `--share-send` añade el envío y las marcas locales de lectura. Cerrar el propietario corta esa vía de acceso.

Un servidor MCP se comunica por entrada y salida estándar. Autoriza el mínimo de chats, limita el acceso a la consola y configura la aprobación de envíos en el cliente. Los servicios externos que reciban resultados de las herramientas podrán ver el contenido entregado. Revisa su política de datos. Consulta la [guía de agentes](docs/agentes.md).

## Actualizaciones

WhatsCLI solo busca versiones nuevas cuando ejecutas `whatscli update` o `whatscli --update`. No envía datos de uso. La consulta con `--check` no bloquea el perfil ni modifica archivos. Si hay una versión que instalar y el perfil seleccionado ya existe, el actualizador reserva su bloqueo antes de descargar el paquete. Si otro proceso lo está usando, se detiene. No abre la base cifrada ni necesita la clave.

El comando descarga por HTTPS el paquete de tu sistema y la lista `checksums.txt` de la misma publicación en GitHub. Comprueba la suma SHA-256, extrae únicamente el ejecutable y lo arranca con `--version` antes de sustituir el instalado. Si una comprobación falla, la versión instalada no cambia.

La suma detecta descargas dañadas, incompletas o alteradas en tránsito. Tanto la suma como el paquete proceden de la misma publicación. No hay una firma digital independiente. También puedes compilar las fuentes de esa versión.

En Linux y macOS el cambio de ejecutable se hace mediante un renombrado atómico. En Windows, WhatsCLI mueve el anterior a un nombre reservado como `whatscli.exe.whatscli-update-123456.old` e intenta restaurarlo si falla el segundo paso. Si Windows aún lo está usando al terminar la instalación, WhatsCLI intenta eliminarlo en el siguiente inicio. Los archivos de copia de seguridad como `whatscli.exe.old` se conservan.

## Recuperación y borrado

| Situación | Acción |
|---|---|
| Solo quieres salir | Si hay una selección, quítala con Esc. Pulsa Ctrl+C. La sesión queda guardada. |
| Se bloqueó el llavero | Desbloquéalo en tu escritorio y vuelve a abrir el mismo perfil. |
| El QR ha caducado | Sal y abre `whatscli` otra vez para obtener uno nuevo. |
| El perfil ya está abierto | Cierra el propietario o inícialo con `--share` si necesitas acceso simultáneo. |
| Quieres desvincular el equipo | Cierra las demás instancias y ejecuta `whatscli logout --confirm` con conexión. Verifica los dispositivos vinculados en el móvil. |
| Perdiste el equipo o sospechas de un acceso | Retira inmediatamente el dispositivo desde WhatsApp en el móvil. No esperes a que el cliente vuelva a conectarse. |
| Perdiste la frase o la clave del llavero | Revoca el dispositivo desde el móvil. Si aceptas perder la copia local, usa `whatscli forget --confirm` y vincula de nuevo. |

`forget` elimina los archivos locales de sesión sin solicitar la desvinculación remota. Al recibir una revocación, WhatsCLI bloquea las nuevas lecturas y elimina el perfil de sesión al cerrar normalmente. Si hay un error de permisos o del llavero, revisa el resultado antes de reutilizar la carpeta.

Para informar de un problema, usa un canal privado con el propietario del repositorio. Incluye la versión, el sistema operativo y los pasos para reproducirlo con `--demo`. Evita adjuntar QR, números de teléfono, capturas de conversaciones reales, salidas JSON privadas, archivos del perfil o credenciales.
