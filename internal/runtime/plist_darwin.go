//go:build darwin

package runtime

import (
	"bytes"
	"encoding/xml"
	"path/filepath"
	"strings"

	"github.com/abenzerps/w8ro/internal/config"
)

const (
	plistHeader = `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" ` +
		`"http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n" +
		`<plist version="1.0">` + "\n" +
		`<dict>` + "\n"
	plistFooter = `</dict>` + "\n" + `</plist>` + "\n"
)

func buildPlist(binaryPath string) ([]byte, error) {
	if !validAbsolutePath(binaryPath) ||
		strings.Contains(binaryPath, string(filepath.Separator)+config.StateDirName) {
		return nil, runtimeError(CodeInvalid)
	}
	var output boundedPlist
	output.writeString(plistHeader)
	output.writeKeyString("Label", Label)
	output.writeKeyString("Program", binaryPath)
	output.writeString("\t<key>ProgramArguments</key>\n")
	output.writeString("\t<array>\n")
	for _, argument := range []string{binaryPath, "gateway", "serve", "--managed"} {
		output.writeString("\t\t<string>")
		output.writeEscaped(argument)
		output.writeString("</string>\n")
	}
	output.writeString("\t</array>\n")
	output.writeString("\t<key>KeepAlive</key>\n\t<true/>\n")
	output.writeString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	output.writeString(plistFooter)
	return output.bytes()
}

type boundedPlist struct {
	buffer bytes.Buffer
	err    error
}

func (output *boundedPlist) write(value []byte) {
	if output.err != nil {
		return
	}
	if len(value) > maxPlistBytes-output.buffer.Len() {
		output.err = runtimeError(CodeInvalid)
		return
	}
	_, output.err = output.buffer.Write(value)
}

func (output *boundedPlist) writeString(value string) {
	output.write([]byte(value))
}

func (output *boundedPlist) writeEscaped(value string) {
	if output.err != nil {
		return
	}
	var escaped bytes.Buffer
	if err := xml.EscapeText(&escaped, []byte(value)); err != nil {
		output.err = runtimeError(CodeInvalid)
		return
	}
	output.write(escaped.Bytes())
	clear(escaped.Bytes())
}

func (output *boundedPlist) writeKeyString(key, value string) {
	output.writeString("\t<key>")
	output.writeEscaped(key)
	output.writeString("</key>\n\t<string>")
	output.writeEscaped(value)
	output.writeString("</string>\n")
}

func (output *boundedPlist) bytes() ([]byte, error) {
	if output.err != nil {
		clear(output.buffer.Bytes())
		return nil, runtimeError(CodeInvalid)
	}
	result := bytes.Clone(output.buffer.Bytes())
	clear(output.buffer.Bytes())
	return result, nil
}
