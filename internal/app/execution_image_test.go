package app

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

func FuzzExecutionImageDataURL(f *testing.F) {
	for _, seed := range []string{
		"image/png;base64,QUJD",
		"image/jpg;base64,QQ==",
		"Image/Heic;name=space%20value;base64,QUI=",
		"image/png;base64,",
		"text/plain;base64,QUJD",
		"image/png;name=%xy;base64,QR==",
		"image/png;base64,Q\nQ==",
		"image/png;base64,Q===",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		if len(value) > 16*1024 {
			return
		}
		image, err := ParseExecutionImage("data:" + value)
		if err != nil {
			if image != (ExecutionImage{}) || err.Error() != "invalid_image" {
				t.Fatal("invalid image produced a value or a noncanonical error")
			}
			return
		}
		mimeType, payload, ok := image.Inline()
		header, encoded, found := strings.Cut(value, ",")
		mediaType, _, _ := strings.Cut(header, ";")
		if !ok || !found || mimeType != mediaType || payload != encoded || payload == "" || strings.ContainsAny(payload, "\r\n") {
			t.Fatal("normalized image lost MIME or base64 invariants")
		}
		// On bounded fuzz input, the standard decoder is an independent oracle
		// for the format-only production validator.
		if _, err := base64.StdEncoding.Strict().DecodeString(payload); err != nil {
			t.Fatal("invalid base64 passed the image validator")
		}
	})
}

func TestExecutionImageFormattingDoesNotExposePayload(t *testing.T) {
	const data = "U0VOVElORUxfSU1BR0U="
	const parameter = "SENTINEL_PARAMETER"
	const address = "https://image.invalid/SENTINEL_ADDRESS"
	inline, err := ParseExecutionImage("data:image/png;name=" + parameter + ";base64," + data)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := ParseExecutionImage(address)
	if err != nil {
		t.Fatal(err)
	}
	content, err := NewImageExecutionContent(inline)
	if err != nil {
		t.Fatal(err)
	}
	user, err := NewExecutionMessage(ExecutionRoleUser, []ExecutionContent{content})
	if err != nil {
		t.Fatal(err)
	}
	part, err := NewToolResultImagePart(remote)
	if err != nil {
		t.Fatal(err)
	}
	name, _ := ParseToolName("capture")
	result, err := NewImageToolResult("call-image", name, []ToolResultPart{part})
	if err != nil {
		t.Fatal(err)
	}
	toolContent, err := NewToolResultExecutionContent(result)
	if err != nil {
		t.Fatal(err)
	}
	tool, err := NewExecutionMessage(ExecutionRoleTool, []ExecutionContent{toolContent})
	if err != nil {
		t.Fatal(err)
	}
	request, err := NewExecutionRequest(ExecutionRequestInput{
		Model: executionRequestFixture(t, false, nil).Model(), Messages: []ExecutionMessage{user, tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{inline, remote, content, user, part, result, toolContent, tool, request, &request} {
		formatted := fmt.Sprintf("%v %+v %#v", value, value, value)
		for _, sentinel := range []string{data, parameter, address} {
			if strings.Contains(formatted, sentinel) {
				t.Fatal("image payload reached formatted request output")
			}
		}
	}
}
