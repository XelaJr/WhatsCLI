package cli

import (
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/mcpserver"
	"github.com/XelaJr/WhatsCLI/internal/update"
	"github.com/spf13/pflag"
)

var (
	errUsage     = errors.New("comando u opciones no válidos, consulta whatscli --help")
	errTTY       = errors.New("abre una terminal interactiva o usa un comando con --json")
	errConfirm   = errors.New("falta --confirm para confirmar esta operación")
	errKey       = errors.New("indica --key con una clave única para este envío")
	errStdin     = errors.New("pasa el mensaje por la entrada estándar con --stdin (máximo 16384 bytes)")
	errTUI       = errors.New("no se pudo abrir la interfaz, comprueba la terminal y la variable TERM")
	errMCP       = errors.New("se interrumpió el transporte MCP")
	errShareSend = errors.New("la sesión compartida es de solo lectura, el propietario debe habilitar --share-send")
	errRelease   = errors.New("versión no válida, escribe un número como 0.2.1")
)

type options struct {
	cmd                                         string
	args                                        []string
	dir                                         string
	password                                    bool
	passwordFD                                  int
	demo, offline, share, shareSend             bool
	json, help, confirm, stdin, sync            bool
	check, timeoutSet                           bool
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
	var version, install bool
	f.BoolVarP(&version, "version", "v", false, "")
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
		o.cmd = "help"
		return o, nil
	}
	if version {
		o.cmd = "version"
	} else if install && o.cmd != "update" {
		// whatscli --update [VERSION] reads like the command.
		o.cmd, o.args = "update", f.Args()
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
  update                           Instalar la última versión publicada
  update --check                   Consultar si hay una versión nueva, sin instalarla
  update VERSIÓN                   Instalar una versión concreta, como 0.2.1
  version                          Mostrar la versión instalada
  license                          Consultar la GPLv3 y los avisos de terceros

Cliente no oficial. Consulta los términos de WhatsApp antes de vincular.
`
