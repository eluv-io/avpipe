package tgi

import "embed"

// Track native includes in the sample cgo dependency graph as well as avpipe.
//
//go:embed session.c session.h sdk/*.h
var _ embed.FS
