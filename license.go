// Package whatscli exposes the license documents shipped with the standalone binary.
package whatscli

import _ "embed"

//go:embed LICENSE
var license string

//go:embed THIRD_PARTY_NOTICES.md
var notices string

// Licenses is available even when only the executable was installed.
func Licenses() string {
	return "WhatsCLI · Copyright © 2026 XelaJr · GPL-3.0-only\n" +
		"Sin garantía, en la medida permitida por la ley.\n" +
		"Fuentes y versiones en https://github.com/XelaJr/WhatsCLI/releases\n\n" +
		license + "\n" + notices
}
