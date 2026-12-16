package cli

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/app"
	"github.com/XelaJr/WhatsCLI/internal/update"
)

// Replaced in tests, which never contact GitHub or touch the test binary.
var (
	newUpdater  = update.New
	executable  = update.Executable
	sessionOpen = app.Busy
)

type updateResult struct {
	Installed string `json:"installed"`
	Version   string `json:"version"`
	Available bool   `json:"available"`
	Updated   bool   `json:"updated"`
	Path      string `json:"path,omitempty"`
	URL       string `json:"url"`
	Restart   bool   `json:"restart,omitempty"`
	// How Version ranks against Installed, when both can be compared.
	known, pinned bool
	order         int
}

// update looks for a release and, unless only a check was requested,
// installs it over the running executable. It never opens the profile.
func (o options) update(ctx context.Context, installed string, stderr io.Writer, interactive bool) (any, error) {
	if o.check || o.timeoutSet {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.timeout)
		defer cancel()
	}
	status := &meter{w: stderr, on: interactive && !o.json}
	defer status.clear()

	u := newUpdater()
	r := updateResult{Installed: installed, pinned: o.release != ""}
	var release update.Release
	if r.pinned {
		release, _ = u.Pinned(o.release)
	} else {
		status.show("Buscando la última versión…")
		var err error
		if release, err = u.Latest(ctx); err != nil {
			return nil, err
		}
	}
	r.Version, r.URL = release.Name, release.Page
	current, known := update.Parse(installed)
	r.known = known
	if known {
		r.order = update.Compare(release.Version, current)
	}
	// A build without a version cannot be ranked. Offer the release.
	r.Available = !known || r.order > 0 || r.pinned && r.order != 0
	if o.check || !r.Available {
		return r, nil
	}

	target, err := executable()
	if err != nil {
		return nil, err
	}
	update.Tidy(target)
	label := "Descargando WhatsCLI " + release.Name
	status.show(label + "…")
	err = u.Install(ctx, release, target, func(done, total int64) {
		if done == total {
			status.show("Verificando e instalando WhatsCLI " + release.Name + "…")
		} else {
			status.progress(label, done, total)
		}
	})
	if err != nil {
		return nil, err
	}
	r.Updated, r.Available, r.Path = true, false, target
	r.Restart = sessionOpen(o.dir)
	return r, nil
}

func (r updateResult) write(b *strings.Builder) {
	installed := safe(r.Installed)
	switch {
	case r.Updated:
		fmt.Fprintf(b, "WhatsCLI actualizado · %s → %s\n", installed, r.Version)
		if r.known && r.order < 0 {
			b.WriteString("Es una versión anterior. Puede que no abra un perfil que ya se usó con una posterior.\n")
		}
		if r.Restart {
			b.WriteString("Hay una sesión abierta con la versión anterior. Ciérrala y vuelve a abrirla para usar la nueva.\n")
		}
		fmt.Fprintf(b, "Novedades en %s\n", r.URL)
	case r.Available && !r.known:
		fmt.Fprintf(b, "Esta copia no tiene número de versión (%s) · Última publicada: %s\n", installed, r.Version)
		b.WriteString("Instálala con whatscli update\n")
	case r.Available:
		fmt.Fprintf(b, "Versión nueva disponible · %s → %s\n", installed, r.Version)
		fmt.Fprintf(b, "Instálala con whatscli update\nNovedades en %s\n", r.URL)
	case r.pinned:
		fmt.Fprintf(b, "WhatsCLI %s · Ya tienes esa versión\n", installed)
	case r.order < 0:
		fmt.Fprintf(b, "WhatsCLI %s · Es posterior a la última versión publicada (%s)\n", installed, r.Version)
	default:
		fmt.Fprintf(b, "WhatsCLI %s · Ya tienes la última versión\n", installed)
	}
}

// meter keeps a single status line on an interactive terminal and stays
// silent otherwise. It overwrites with spaces instead of escape sequences,
// which the classic Windows console would print.
type meter struct {
	w     io.Writer
	on    bool
	width int
	drawn time.Time
}

func (m *meter) show(text string) {
	if !m.on {
		return
	}
	width := utf8.RuneCountInString(text)
	fmt.Fprint(m.w, "\r", text, strings.Repeat(" ", max(m.width-width, 0)))
	m.width, m.drawn = width, time.Now()
}

func (m *meter) progress(label string, done, total int64) {
	if !m.on || time.Since(m.drawn) < 100*time.Millisecond {
		return
	}
	if total > 0 {
		m.show(fmt.Sprintf("%s · %s de %s MB (%d %%)", label, megabytes(done), megabytes(total), done*100/total))
	} else {
		m.show(fmt.Sprintf("%s · %s MB", label, megabytes(done)))
	}
}

func (m *meter) clear() {
	if m.width > 0 {
		fmt.Fprint(m.w, "\r", strings.Repeat(" ", m.width), "\r")
		m.width = 0
	}
}

func megabytes(n int64) string {
	return strings.Replace(strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64), ".", ",", 1)
}
