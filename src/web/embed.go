package web

import (
	"embed"
	"fmt"
	"html/template"
	"io/fs"
)

//go:embed templates/*.html static/*
var assets embed.FS

var pageNames = []string{
	"auth.html",
	"overview.html",
	"servers.html",
	"users.html",
	"user_edit.html",
	"settings.html",
	"error.html",
}

// ParsePageTemplates pairs layout.html with each individual page template so
// page-level {{define "content"}} blocks do not collide.
func ParsePageTemplates() (map[string]*template.Template, error) {
	funcs := template.FuncMap{
		"eq": func(a, b any) bool {
			return fmt.Sprint(a) == fmt.Sprint(b)
		},
	}
	pages := make(map[string]*template.Template, len(pageNames))
	for _, name := range pageNames {
		tmpl, err := template.New("layout.html").Funcs(funcs).ParseFS(
			assets,
			"templates/layout.html",
			"templates/"+name,
		)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		pages[name] = tmpl
	}
	return pages, nil
}

// StaticFS returns the embedded static assets filesystem rooted at static/.
func StaticFS() (fs.FS, error) {
	return fs.Sub(assets, "static")
}

// LogoPNG returns the embedded 256x256 PNG brand logo.
func LogoPNG() ([]byte, error) {
	return assets.ReadFile("static/logo.png")
}
