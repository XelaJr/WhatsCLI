package cli

import (
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/mcpserver"
	"github.com/XelaJr/WhatsCLI/internal/update"
	"github.com/spf13/pflag"
)

var (
	errUsage      = errors.New("comando u opciones no válidos, consulta whatscli --help")
	errTTY        = errors.New("abre una terminal interactiva o usa un comando con --json")
	errConfirm    = errors.New("falta --confirm para confirmar esta operación")
	errKey        = errors.New("indica --key con una clave única para este envío")
	errStdin      = errors.New("pasa el mensaje por la entrada estándar con --stdin (máximo 16384 bytes)")
	errTUI        = errors.New("no se pudo abrir la interfaz, comprueba la terminal y la variable TERM")
	errMCP        = errors.New("se interrumpió el transporte MCP")
	errShareSend  = errors.New("la sesión compartida es de solo lectura, el propietario debe habilitar --share-send")
	errRelease    = errors.New("versión no válida, usa por ejemplo whatscli update --version v0.2.3")
	errUpdateBusy = errors.New("el perfil está en uso. Cierra las demás sesiones de WhatsCLI y vuelve a intentar la actualización")
)

type options struct {
	cmd                                         string
	args                                        []string
	dir                                         string
	password                                    bool
	passwordFD                                  int
	demo, offline, share, shareSend             bool
	json, help, confirm, stdin, sync            bool
	check, timeoutSet, updateHelp               bool
	chat, to, query, filter, cursor, reply, key string
	release                                     string
	limit                                       int
	timeout                                     time.Duration
	policy                                      mcpserver.Policy
}

var validFlags = map[string][]string{
	"ui":       {"demo", "share", "share-send", "offline"},
	"login":    {},
	"status":   {"demo", "json", "timeout"},
	"chats":    {"demo", "json", "timeout", "sync", "limit", "cursor", "query", "filter"},
	"messages": {"demo", "json", "timeout", "sync", "limit", "cursor", "chat"},
	"search":   {"demo", "json", "timeout", "sync", "limit", "cursor", "chat", "query"},
	"send":     {"demo", "json", "timeout", "to", "stdin", "key", "reply-to", "confirm"},
	"sync":     {"demo", "json", "timeout"},
	"serve":    {"demo", "share-send"},
	"mcp":      {"demo", "allow-chat", "all-chats", "allow-send", "offline"},
	"logout":   {"confirm", "json", "timeout"},
	"forget":   {"confirm", "json"},
	"update":   {"check", "json", "timeout"},
	"version":  {"json"},
	"license":  {"json"},
	"help":     {"json"},
}

func parse(args []string) (o options, err error) {
	f := pflag.NewFlagSet("whatscli", pflag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.BoolVarP(&o.help, "help", "h", false, "")
	var install bool
	var version string
	f.StringVarP(&version, "version", "v", "", "")
	f.Lookup("version").NoOptDefVal = "true"
	f.BoolVar(&install, "update", false, "")
	f.BoolVar(&o.check, "check", false, "")
	f.StringVar(&o.dir, "data-dir", "", "")
	f.BoolVar(&o.password, "passphrase", false, "")
	f.IntVar(&o.passwordFD, "passphrase-fd", -1, "")
	f.BoolVar(&o.json, "json", false, "")
	f.BoolVar(&o.demo, "demo", false, "")
	f.BoolVar(&o.offline, "offline", false, "")
	f.BoolVar(&o.share, "share", false, "")
	f.BoolVar(&o.shareSend, "share-send", false, "")
	f.BoolVar(&o.confirm, "confirm", false, "")
	f.BoolVar(&o.stdin, "stdin", false, "")
	f.BoolVar(&o.sync, "sync", false, "")
	f.DurationVar(&o.timeout, "timeout", 45*time.Second, "")
	f.StringVar(&o.chat, "chat", "", "")
	f.StringVar(&o.to, "to", "", "")
	f.StringVar(&o.reply, "reply-to", "", "")
	f.StringVar(&o.key, "key", "", "")
	f.StringVarP(&o.query, "query", "q", "", "")
	f.StringVar(&o.filter, "filter", "", "")
	f.IntVarP(&o.limit, "limit", "n", 50, "")
	f.StringVar(&o.cursor, "cursor", "", "")
	f.BoolVar(&o.policy.All, "all-chats", false, "")
	f.BoolVar(&o.policy.Send, "allow-send", false, "")
	f.StringArrayVar(&o.policy.Chats, "allow-chat", nil, "")
	if e := f.Parse(args); e != nil {
		o.json = o.json || slices.Contains(args, "--json")
		return o, errUsage
	}
	o.cmd = "ui"
	if f.NArg() > 0 {
		o.cmd = f.Arg(0)
		o.args = f.Args()[1:]
	}
	if o.cmd == "demo" {
		o.demo = true
		o.cmd = "ui"
	}
	if o.cmd == "upgrade" {
		o.cmd = "update"
	}
	if o.help || o.cmd == "help" {
		o.updateHelp = install || o.cmd == "update" || o.cmd == "help" && f.Arg(1) == "update"
		o.cmd = "help"
		return o, nil
	}
	if install && o.cmd != "update" {
		// whatscli --update [VERSION] reads like the command.
		o.cmd, o.args = "update", f.Args()
	}
	if f.Changed("version") {
		// With update, --version=X supplies the release directly and
		// --version X leaves X as a positional argument. Keep the global
		// --version and -v shortcuts when no release was specified.
		if o.cmd == "update" && version != "true" {
			o.args = append(o.args, version)
		} else if o.cmd != "update" || len(o.args) == 0 {
			show, e := strconv.ParseBool(version)
			if e != nil {
				return o, errUsage
			}
			if show {
				o.cmd = "version"
			}
		}
	}
	o.timeoutSet = f.Changed("timeout")
	allowed, ok := validFlags[o.cmd]
	if !ok {
		return o, errUsage
	}
	f.Visit(func(flag *pflag.Flag) {
		switch flag.Name {
		case "data-dir", "passphrase", "passphrase-fd", "help", "version", "update":
		default:
			if !slices.Contains(allowed, flag.Name) {
				err = errUsage
			}
		}
	})
	if err != nil || o.timeout <= 0 || o.timeout > 10*time.Minute || o.limit < 1 || o.limit > 200 ||
		f.Changed("passphrase-fd") && o.passwordFD < 3 || o.passwordFD >= 3 && o.password ||
		o.policy.Send && o.offline || o.shareSend && o.offline ||
		o.demo && (o.password || o.passwordFD >= 3) || f.Changed("data-dir") && strings.TrimSpace(o.dir) == "" {
		return o, errUsage
	}
	switch o.cmd {
	case "messages":
		if len(o.args) == 1 && o.chat == "" {
			o.chat = o.args[0]
			o.args = nil
		}
		if o.chat == "" {
			return o, errUsage
		}
	case "search":
		if len(o.args) == 1 && o.query == "" {
			o.query = o.args[0]
			o.args = nil
		}
		if strings.TrimSpace(o.query) == "" {
			return o, errUsage
		}
	case "chats":
		if !slices.Contains([]string{"", "group", "direct", "unread"}, o.filter) {
			return o, errUsage
		}
	case "send":
		if o.to == "" {
			return o, errUsage
		}
		if !o.stdin {
			return o, errStdin
		}
		if o.confirm && o.key == "" {
			return o, errKey
		}
	case "logout", "forget":
		if !o.confirm {
			return o, errConfirm
		}
	case "update":
		if len(o.args) == 1 && !o.check {
			if !update.Valid(o.args[0]) {
				return o, errRelease
			}
			o.release = o.args[0]
			o.args = nil
		}
	case "mcp":
		if e := o.policy.Validate(); e != nil {
			return o, e
		}
	}
	if len(o.args) != 0 {
		return o, errUsage
	}
	return o, nil
}

func (o options) helpText() string {
	if o.updateHelp {
		return updateUsage
	}
	return usage
}

const updateUsage = `WhatsCLI  ·  Actualizar el programa

  whatscli --update                 Instalar la última versión estable
  whatscli update                   Equivale a whatscli --update
  whatscli update --check           Consultar la última versión sin instalarla
  whatscli update --version v0.2.3  Elegir una versión concreta
  whatscli --version                Mostrar la versión instalada

Puedes usar --check con la interfaz abierta. Para instalar, cierra las demás
sesiones de WhatsCLI. Se comprueban la suma SHA-256 y el arranque del nuevo
ejecutable antes de sustituir el anterior. No se necesita la clave del perfil.

Solo se instala una versión anterior o preliminar si la eliges expresamente.
Una versión anterior podría no abrir tu perfil.

  --json                            Emitir un único resultado sin progreso
  --timeout 2m                      Limitar el tiempo de la operación
  --data-dir RUTA                   Seleccionar el perfil que se debe comprobar
`

const usage = `WhatsCLI  ·  WhatsApp en la terminal

  whatscli                         Abrir la interfaz o vincular por QR
  whatscli --demo                  Probar con datos ficticios y sin red
  whatscli login                   Vincular y volver a la consola
  whatscli --offline               Consultar el historial local sin conectar

Teclado y pantalla
  F1                               Consultar atajos y ajustes de pantalla
  F2                               Mostrar u ocultar fotos y stickers
  F3                               Alternar la ocultación al perder el foco
  F4 o clic                        Abrir la última imagen visible o la elegida
  1 / 0 en Kitty                   Ver al 100 % o ajustar a la ventana
  Ctrl+P                           Ocultar la pantalla o volver al chat

Consultas
  status                           Estado de la sesión guardada
  chats [-q TEXTO] [--filter TIPO] Conversaciones, grupos y no leídos
  messages ID                      Leer un chat sin marcarlo como leído
  search TEXTO [--chat ID]         Buscar por prefijos de palabras
  sync                             Conectar y esperar los cambios pendientes

  --json                           Salida estructurada para programas
  --sync                           Sincronizar antes de una consulta
  --limit N --cursor TOKEN         Páginas de 1 a 200 elementos
  --filter direct|group|unread     Filtrar la lista de chats
  --timeout 45s                     Tiempo máximo de un comando breve

Envío
  send --to ID --stdin [--reply-to ID_MENSAJE]
    Comprueba el destinatario. Para enviar añade --confirm --key CLAVE.
    El texto se lee desde stdin. Reutiliza la misma clave al reintentar.

Acceso local
  --share                          Compartir lectura mientras la interfaz esté abierta
  serve                            Mantener la conexión en primer plano
  --share-send                     Permitir también escribir desde el mismo usuario
  mcp --allow-chat ID              MCP por stdio. Repite la opción para más chats.
  mcp --all-chats                  MCP con lectura de todos los chats
  --allow-send                     Habilitar envíos MCP solo a chats concretos

Perfil
  --data-dir RUTA                  Usar un perfil independiente y privado
  --passphrase                     Crear el perfil con una frase de paso
  --passphrase-fd N                ` + passwordFDHelp + `
  logout --confirm                 Desvincular el dispositivo y borrar datos locales
  forget --confirm                 Borrar solo datos locales, sin desvincular

Programa
  update o --update                Instalar la última versión estable
  update --check                   Consultar si hay una versión nueva, sin instalarla
  update --version VERSIÓN         Instalar una versión concreta, como v0.2.3
  version                          Mostrar la versión instalada
  license                          Consultar la GPLv3 y los avisos de terceros

Cliente no oficial. Consulta los términos de WhatsApp antes de vincular.
`
