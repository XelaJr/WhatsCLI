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
go test -race -shuffle=on -count=3 ./...
```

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
- En una pseudoterminal se comprueba que al pegar varias líneas solo se envía un mensaje tras pulsar Intro y que el teclado no modifica el borrador mientras está oculta la pantalla.
- En Linux se comprueba que la espera de un llavero sin respuesta respeta el tiempo límite del comando. En una sesión de escritorio aislada también se verificaron la recuperación de una clave desde el llavero y la cancelación de la frase de paso.
- Para comprobar el acceso a la red se generó un QR real en una terminal de prueba y se verificó su legibilidad en memoria. Se canceló el proceso sin vincular un teléfono. Esta comprobación queda fuera de las pruebas automáticas.

La vinculación completa, el historial y la entrega real entre teléfonos necesitan una cuenta autorizada. Para probarlos en privado, vincula el móvil, deja que finalice la primera sincronización, comprueba los chats y vuelve a abrir la aplicación. Deberías recuperar la sesión sin un segundo QR. Puedes usar tu conversación contigo mismo para comprobar el envío de texto y las respuestas.
