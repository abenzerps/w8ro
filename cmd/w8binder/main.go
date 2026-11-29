package main

import (
	"crypto/rand"
	"encoding/json"
	"flag"
	"io"
	"os"
)

type cliOptions struct {
	profilesDir    string
	repositoryRoot string
	privateRoot    string
	outputPath     string
	productVersion string
	targetGOOS     string
	targetGOARCH   string
	targetGOARM64  string
}

func main() {
	options, ok := parseCLI(os.Args[1:])
	if !ok {
		_ = writePublicResult(os.Stdout, os.Stderr, emptyEvidence(codeInvalidArguments), false)
		os.Exit(2)
	}
	result, success := executeBinder(binderConfig{
		profilesDir:    options.profilesDir,
		repositoryRoot: options.repositoryRoot,
		privateRoot:    options.privateRoot,
		outputPath:     options.outputPath,
		productVersion: options.productVersion,
		targetGOOS:     options.targetGOOS,
		targetGOARCH:   options.targetGOARCH,
		targetGOARM64:  options.targetGOARM64,
		entropy:        rand.Reader,
		commands:       osCommandRunner{},
		executablePath: executablePath,
	})
	if !writePublicResult(os.Stdout, os.Stderr, result, success) {
		os.Exit(1)
	}
}

func parseCLI(args []string) (cliOptions, bool) {
	flags := flag.NewFlagSet("w8binder", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var options cliOptions
	flags.StringVar(&options.profilesDir, "profiles-dir", "", "")
	flags.StringVar(&options.repositoryRoot, "repository-root", "", "")
	flags.StringVar(&options.privateRoot, "private-root", "", "")
	flags.StringVar(&options.outputPath, "output", "", "")
	flags.StringVar(&options.productVersion, "version", "", "")
	flags.StringVar(&options.targetGOOS, "goos", "", "")
	flags.StringVar(&options.targetGOARCH, "goarch", "", "")
	flags.StringVar(&options.targetGOARM64, "goarm64", "", "")
	seen := make(map[string]bool)
	parseErr := flags.Parse(args)
	flags.Visit(func(current *flag.Flag) {
		seen[current.Name] = true
	})
	if parseErr != nil || flags.NArg() != 0 ||
		options.profilesDir == "" || options.repositoryRoot == "" ||
		options.privateRoot == "" || options.outputPath == "" ||
		!seen["version"] || !validReleaseVersion(options.productVersion) ||
		!seen["goos"] || !seen["goarch"] || !seen["goarm64"] ||
		!validBuildTarget(options.targetGOOS) || !validBuildTarget(options.targetGOARCH) ||
		!validGOARM64(options.targetGOARM64) {
		return cliOptions{}, false
	}
	return options, true
}

func writePublicResult(
	stdout, stderr io.Writer,
	result binderEvidence,
	success bool,
) bool {
	encoder := json.NewEncoder(stdout)
	encoder.SetEscapeHTML(true)
	if encoder.Encode(result) != nil {
		success = false
		result.Compile.Code = codeEvidenceFailed
	}
	if !success {
		_, _ = io.WriteString(stderr, "w8binder: "+result.Compile.Code+"\n")
	}
	return success
}

func executablePath() (string, error) {
	return os.Executable()
}
