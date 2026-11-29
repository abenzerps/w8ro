package main

import (
	"sort"
	"strings"

	"github.com/abenzerps/w8ro/internal/providers"
)

func loadBinderValues(config binderConfig) (map[string]*decodedProfile, error) {
	return readProfilesDirectory(config.profilesDir, providers.Specs())
}

func profileLiterals(profiles map[string]*decodedProfile) [][]byte {
	var values [][]byte
	for _, profile := range profiles {
		for _, value := range profile.values {
			values = append(values, value)
		}
	}
	return values
}

func profileIdentities() string {
	var identities []string
	for _, spec := range providers.Specs() {
		identities = append(identities, spec.Provider+"/"+spec.ProfileID+"@"+spec.ProfileVersion)
	}
	sort.Strings(identities)
	return strings.Join(identities, ";")
}

func separateProfilePaths(source, repository, private, output string) bool {
	paths := []string{source, repository, private, output}
	for first := range paths {
		for second := first + 1; second < len(paths); second++ {
			if paths[first] == paths[second] || pathWithin(paths[first], paths[second]) || pathWithin(paths[second], paths[first]) {
				return false
			}
		}
	}
	return true
}

func profileDirectoryPath(path string) (string, error) {
	cleaned, err := cleanAbsolute(path)
	if err != nil || cleaned != path {
		return "", invalidProfile()
	}
	return cleaned, nil
}
