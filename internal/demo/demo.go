// Package demo exercises the real UI, encrypted store and agent interfaces
// with fictional conversations. It never constructs a WhatsApp connection.
package demo

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

type Transport struct{}

func (Transport) NewMessageID() string {
	var id [10]byte
	rand.Read(id[:])
	return "demo-" + hex.EncodeToString(id[:])
}

func (Transport) Send(ctx context.Context, _ model.Message, _ *model.Message, _ uint32) (int64, error) {
	return time.Now().Unix(), ctx.Err()
}

// Only the demo stores an uploaded JPEG in place of a download reference.
// Its encrypted index is temporary and there is no remote media server.
func (Transport) SendImage(ctx context.Context, _ model.Message, _ *model.Message, _ uint32,
	photo model.ImageUpload) (int64, error) {
	if err := photo.SaveReference(ctx, photo.JPEG); err != nil {
		return 0, err
	}
	return time.Now().Unix(), ctx.Err()
}

func Status() model.Status {
	return model.Status{State: "online", Linked: true, Online: true, Synced: true, Demo: true}
}

type thread struct {
	name   string
	last   time.Duration
	unread int
	lines  []string
}

const PrimaryChat = "12025550101@s.whatsapp.net"

//go:embed media/faro.jpg
var lighthouse []byte

//go:embed media/corazon.webp
var heart []byte

//go:embed media/faro-completo.jpg
var fullLighthouse []byte

//go:embed media/corazon-completo.webp
var fullHeart []byte

// Keep the full-size fixtures out of the index. The demo follows the same
// two-stage loading path as a linked profile without touching the network.
func (Transport) DownloadImage(ctx context.Context, ref []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ref) >= 3 && len(ref) <= model.MaxImageBytes && ref[0] == 0xff && ref[1] == 0xd8 && ref[2] == 0xff {
		return ref, nil
	}
	switch string(ref) {
	case "demo:faro":
		return fullLighthouse, nil
	case "demo:corazon":
		return fullHeart, nil
	default:
		return nil, model.ErrNotFound
	}
}

func Seed(ctx context.Context, sink model.Sink, now time.Time) error {
	const minute = time.Minute
	const hour = time.Hour
	chats := []thread{
		{"Clara Vidal", minute, 2, []string{
			"[Foto] Por fin he revelado el carrete de la excursión",
			">¡Qué luz! ¿Es desde el mirador de arriba?",
			"Sí, justo antes de que empezara a llover.",
			"Hay otra en la que sales corriendo con la mochila abierta.",
			">Esa va directa al álbum familiar.",
			"Te la paso luego 😂",
			">Por cierto, ¿al final encontraste las gafas?",
			"En el bolsillo pequeño de la mochila. Cómo no.",
			">Menos mal, ya me veía subiendo a buscarlas.",
			"Me debes una visita a la costa.",
			">El finde que viene, si el tiempo acompaña.",
			"Trato hecho.",
			">He encontrado dos rutas desde el pueblo.",
			">Una pasa por el pinar y la otra bordea los acantilados.",
			"Me gusta más la segunda.",
			"¿Se puede volver por la playa?",
			">Con marea baja, sí. Voy a mirar los horarios.",
			"[Audio] 0:18",
			">Al mediodía estará baja. Tenemos margen.",
			"Pues ya tenemos plan.",
			"¿Sigues con ganas de ir al faro el sábado?",
			">Sí, he mirado la ruta esta mañana.",
			">Son 9 km desde la estación, casi todo al lado del mar.",
			"Perfecto, así dejamos el coche en casa.",
			"¿A qué hora sale el tren?",
			">Hay uno a las 8:42 y otro a las 9:15.",
			"El primero. Luego se llena el paseo.",
			">Hecho. ¿Llevo algo de fruta y el café?",
			"Sí, yo llevo los bocatas.",
			"[Foto] Mira cómo se ve el faro al atardecer.",
			">[Sticker]",
			"¿Quedamos a las 8:30 debajo del reloj?",
		}},
		{"Diego Soto", 18 * minute, 0, []string{"¿Tienes el libro que te dejé?", ">Sí, te lo llevo el jueves.", "Genial, gracias."}},
		{"Inés Martín", 43 * minute, 1, []string{">¿Llegaste bien?", "¡Sí! Acabo de entrar en casa."}},
		{"Leo", 2 * hour, 0, []string{"¿Te apuntas a correr mañana?", ">Esta vez paso, tengo fisio."}},
		{"Marta Gil", 4 * hour, 0, []string{">¿Qué tal ha salido?", "¡El primer pan de la temporada ha quedado genial!"}},
		{"Nico Ramos", 8 * hour, 0, []string{"Ya tengo las entradas.", ">Te debo una."}},
		{"Paula Costa", 25 * hour, 0, []string{"Te mando la receta esta noche."}},
		{"Andrés Ruiz", 30 * hour, 0, []string{"[Audio] 0:27"}},
		{"Lucía", 52 * hour, 0, []string{"Al final nos vemos el domingo."}},
		{"Hugo Mora", 78 * hour, 0, []string{"¡Felicidades! 🎉", ">¡Muchas gracias!"}},
	}
	groups := []thread{
		{"Club de montaña", 9 * minute, 3, []string{"El refugio abre en enero.", "Quedan seis plazas para la travesía.", "Llevo el mapa en papel.", "¿Quién se apunta?"}},
		{"Cena del viernes", 35 * minute, 0, []string{"Reservado para ocho.", ">¿A las nueve?", "A las nueve y media."}},
		{"Familia", hour, 1, []string{"Ya han florecido los almendros", "[Sticker]"}},
		{"La videoteca", 5 * hour, 0, []string{"Esta semana toca un clásico.", "Voto por cine de aventuras."}},
		{"Huerto urbano", 27 * hour, 0, []string{"He dejado las llaves en la caja."}},
		{"Vuelta en bici", 71 * hour, 0, []string{"Salimos del parque a las diez."}},
	}
	b := model.Batch{History: true}
	for idx, thread := range append(chats, groups...) {
		isGroup := idx >= len(chats)
		id := fmt.Sprintf("120255501%02d@s.whatsapp.net", idx+1)
		if isGroup {
			id = fmt.Sprintf("120363000000000%03d@g.us", idx+1-len(chats))
		}
		last := now.Add(-thread.last)
		b.Chats = append(b.Chats, model.Chat{ID: id, Name: thread.name, Group: isGroup, NamePriority: 2, Timestamp: last.Unix(), Unread: thread.unread})
		for j, line := range thread.lines {
			fromMe := strings.HasPrefix(line, ">")
			content := strings.TrimPrefix(line, ">")
			m := model.Message{
				ID: fmt.Sprintf("demo-%02d-%02d", idx+1, j+1), ChatID: id,
				Timestamp: last.Add(-time.Duration(len(thread.lines)-j-1) * 95 * time.Second).Unix(),
				Kind:      "text", Text: content, FromMe: fromMe, Sender: thread.name, SenderID: id,
			}
			if idx == 0 && j < 20 {
				m.Timestamp -= int64(24 * 60 * 60)
				if j < 12 {
					m.Timestamp -= int64(48 * 60 * 60)
				}
			}
			if strings.HasPrefix(content, "[Foto]") {
				m.Kind = "image"
				m.Media = &model.Media{Thumbnail: lighthouse, Download: []byte("demo:faro")}
			}
			if content == "[Sticker]" {
				m.Kind = "sticker"
				m.Media = &model.Media{Thumbnail: heart, Download: []byte("demo:corazon")}
			}
			if strings.HasPrefix(content, "[Audio]") {
				m.Kind = "audio"
			}
			if isGroup {
				i := (j + idx) % len(chats)
				m.Sender = chats[i].name
				m.SenderID = fmt.Sprintf("120255501%02d@s.whatsapp.net", i+1)
			}
			if fromMe {
				m.Sender = ""
				m.SenderID = ""
				m.Status = "read"
			}
			b.Messages = append(b.Messages, m)
		}
	}
	return sink.Apply(ctx, b)
}
