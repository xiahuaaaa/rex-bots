package rexassets

import "embed"

//go:embed observer.lua rex-bots.lua
var FS embed.FS

//go:embed observer.lua
var ObserverLua string

//go:embed rex-bots.lua
var PluginLua string
