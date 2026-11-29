package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

const corpusHostModelPlaceholder = "SENTINEL_HOST_MODEL"

func TestClientRequestCorpusProducesWellFormedGatewayResponses(t *testing.T) {
	t.Parallel()
	upstream := newBenchmarkUpstream(t, benchmarkUpstreamConfig{events: 1})
	address := newBenchmarkGateway(t, upstream)
	client := &http.Client{Timeout: 30 * time.Second}
	root := filepath.Join("..", "..", "internal", "gateway", "testdata")
	directories := []string{"hermes-v0.22.5", "openclaw-2026.10.7", "opencode-v2.1.4", "generic-openai-sdk"}
	var report strings.Builder
	for _, directory := range directories {
		entries, err := os.ReadDir(filepath.Join(root, directory))
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
				names = append(names, entry.Name())
			}
		}
		sort.Strings(names)
		if len(names) == 0 {
			t.Fatalf("%s has no corpus inputs", directory)
		}
		for _, name := range names {
			body, err := os.ReadFile(filepath.Join(root, directory, name))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(body, []byte(corpusHostModelPlaceholder)) {
				t.Fatalf("%s/%s has no host model placeholder", directory, name)
			}
			body = bytes.ReplaceAll(body, []byte(corpusHostModelPlaceholder), []byte(gatewayHarnessHostModel))
			beforeExecutions := upstream.executionCalls.Load()
			status, responseBody := corpusGatewayRequest(t, client, address, body)
			executed := upstream.executionCalls.Load() > beforeExecutions
			code, wellFormed := corpusResponseDisposition(status, responseBody)
			if !wellFormed {
				t.Errorf("%s/%s has malformed response: %d/%q", directory, name, status, responseBody)
			}
			fmt.Fprintf(&report, "%s/%s\tstatus=%d\tcode=%s\texecuted=%t\n", directory, name, status, code, executed)
		}
	}
	if path := os.Getenv("W8RO_CORPUS_DISPOSITION_PATH"); path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(report.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func corpusGatewayRequest(t *testing.T, client *http.Client, address string, body []byte) (int, []byte) {
	t.Helper()
	request, err := http.NewRequest(
		http.MethodPost,
		"http://"+address+"/v1/chat/completions",
		bytes.NewReader(body),
	)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+gatewayHarnessKey)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	responseBody := make([]byte, 0, 4096)
	buffer := make([]byte, 4096)
	for {
		read, readErr := response.Body.Read(buffer)
		responseBody = append(responseBody, buffer[:read]...)
		if readErr != nil {
			break
		}
		if len(responseBody) > 1<<20 {
			t.Fatal("corpus response exceeds the bounded read")
		}
	}
	return response.StatusCode, responseBody
}

func corpusResponseDisposition(status int, body []byte) (string, bool) {
	if status == http.StatusOK && bytes.HasPrefix(body, []byte("data: ")) {
		if !bytes.HasSuffix(body, []byte("data: [DONE]\n\n")) {
			return "", false
		}
		for _, line := range bytes.Split(bytes.TrimSuffix(body, []byte("\n\n")), []byte("\n")) {
			if len(line) != 0 && !bytes.HasPrefix(line, []byte("data: ")) {
				return "", false
			}
		}
		return "", true
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(body, &envelope) != nil {
		return "", false
	}
	if status == http.StatusOK {
		_, present := envelope["choices"]
		return "", present
	}
	var failure struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &failure) != nil || failure.Error.Code == "" || failure.Error.Message == "" {
		return "", false
	}
	return failure.Error.Code, true
}
