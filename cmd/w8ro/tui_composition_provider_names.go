package main

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/app"
)

func tuiProviderDisplayNames(descriptors []app.ProviderDescriptor) map[string]string {
	names := make(map[string]string, len(descriptors))
	for _, descriptor := range descriptors {
		name := descriptor.DisplayName
		if len(name) == 0 || len(name) > 128 || !utf8.ValidString(name) || strings.TrimSpace(name) != name {
			continue
		}
		if strings.ContainsFunc(name, unicode.IsControl) {
			continue
		}
		names[descriptor.ProviderID.String()] = name
	}
	return names
}

func tuiProviderName(names map[string]string, providerID string) string {
	if name := names[providerID]; name != "" {
		return name
	}
	return providerID
}
