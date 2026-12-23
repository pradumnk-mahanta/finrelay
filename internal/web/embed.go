package web

import (
	"embed"
	"html/template"
	"io/fs"
)

//go:embed templates/*.html static/*
var assets embed.FS

// ParseTemplates parses the embedded Admin Dashboard HTML templates.
func ParseTemplates() (*template.Template, error) {
	return template.ParseFS(assets, "templates/*.html")
}

// StaticFS returns the embedded static assets filesystem rooted at static/.
func StaticFS() (fs.FS, error) {
	return fs.Sub(assets, "static")
}
