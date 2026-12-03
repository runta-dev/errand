package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	keyBytes, err := base64.StdEncoding.DecodeString(os.Getenv("APPLE_ASC_KEY_BASE64"))
	if err != nil {
		return fmt.Errorf("decode API key: %w", err)
	}
	block, _ := pem.Decode(keyBytes)
	if block == nil {
		return fmt.Errorf("missing API key PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("parse API key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve.Params().BitSize != 256 {
		return fmt.Errorf("expected P-256 API key")
	}
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": os.Getenv("APPLE_ASC_KEY_ID"), "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{"iss": os.Getenv("APPLE_ASC_ISSUER_ID"), "iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix(), "aud": "appstoreconnect-v1"})
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	first, second, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return err
	}
	signature := append(first.FillBytes(make([]byte, 32)), second.FillBytes(make([]byte, 32))...)
	token := unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)
	if os.Getenv("FENNEC_ENABLE_FOCUS") == "true" {
		return enableFocus(token)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	failed := false
	for _, path := range []string{"bundleIds?filter[identifier]=com.runta.fennec", "certificates?limit=100", "devices?filter[platform]=MAC_OS&limit=100"} {
		request, err := http.NewRequest(http.MethodGet, "https://api.appstoreconnect.apple.com/v1/"+path, nil)
		if err != nil {
			return err
		}
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
		response.Body.Close()
		if err != nil {
			return err
		}
		var result struct {
			Data []struct {
				ID         string         `json:"id"`
				Attributes map[string]any `json:"attributes"`
			} `json:"data"`
			Errors []struct {
				Status string `json:"status"`
				Code   string `json:"code"`
				Title  string `json:"title"`
				Detail string `json:"detail"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return fmt.Errorf("HTTP %d: invalid JSON", response.StatusCode)
		}
		fmt.Printf("GET %s: HTTP %d\n", path, response.StatusCode)
		for _, item := range result.Data {
			allowed := map[string]any{"id": item.ID}
			for _, field := range []string{"identifier", "platform", "certificateType", "expirationDate", "status"} {
				if value, found := item.Attributes[field]; found {
					allowed[field] = value
				}
			}
			encoded, _ := json.Marshal(allowed)
			fmt.Println(string(encoded))
		}
		for _, problem := range result.Errors {
			fmt.Printf("%s %s: %s — %s\n", problem.Status, problem.Code, problem.Title, problem.Detail)
		}
		failed = failed || response.StatusCode != http.StatusOK
	}
	if failed {
		return fmt.Errorf("Apple provisioning access check failed; no account changes made")
	}
	return nil
}

func enableFocus(token string) error {
	call := func(method, path string, payload any, target any) error {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(encoded)
		}
		request, err := http.NewRequest(method, "https://api.appstoreconnect.apple.com/v1/"+path, body)
		if err != nil {
			return err
		}
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		fmt.Printf("%s %s: HTTP %d\n", method, path, response.StatusCode)
		if response.StatusCode >= 300 {
			var failure struct {
				Errors []struct{ Code, Title, Detail string }
			}
			if err := json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(&failure); err != nil {
				return fmt.Errorf("Apple HTTP %d", response.StatusCode)
			}
			for _, problem := range failure.Errors {
				fmt.Printf("%s: %s — %s\n", problem.Code, problem.Title, problem.Detail)
			}
			return fmt.Errorf("Apple rejected Focus provisioning; no profile or certificate created")
		}
		return json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(target)
	}
	var identifiers struct {
		Data []struct {
			ID         string
			Attributes struct{ Identifier string }
		}
	}
	if err := call(http.MethodGet, "bundleIds?filter[identifier]=com.runta.fennec", nil, &identifiers); err != nil {
		return err
	}
	bundleID := ""
	for _, identifier := range identifiers.Data {
		if identifier.Attributes.Identifier == "com.runta.fennec" {
			bundleID = identifier.ID
		}
	}
	if bundleID == "" {
		var created struct{ Data struct{ ID string } }
		payload := map[string]any{"data": map[string]any{"type": "bundleIds", "attributes": map[string]string{"identifier": "com.runta.fennec", "name": "Fennec Desktop", "platform": "UNIVERSAL"}}}
		if err := call(http.MethodPost, "bundleIds", payload, &created); err != nil {
			return err
		}
		bundleID = created.Data.ID
	}
	if bundleID == "" {
		return fmt.Errorf("Apple returned no bundle ID resource")
	}
	fmt.Printf("Desktop bundle ID: %s (com.runta.fennec)\n", bundleID)
	var capabilities struct {
		Data []struct {
			Attributes struct{ CapabilityType string }
		}
	}
	if err := call(http.MethodGet, "bundleIds/"+bundleID+"/bundleIdCapabilities", nil, &capabilities); err != nil {
		return err
	}
	for _, capability := range capabilities.Data {
		fmt.Printf("Existing capability: %s\n", capability.Attributes.CapabilityType)
		if capability.Attributes.CapabilityType == "USERNOTIFICATIONS_COMMUNICATION" || capability.Attributes.CapabilityType == "COMMUNICATION_NOTIFICATIONS" {
			return nil
		}
	}
	payload := map[string]any{"data": map[string]any{"type": "bundleIdCapabilities", "attributes": map[string]string{"capabilityType": "COMMUNICATION_NOTIFICATIONS"}, "relationships": map[string]any{"bundleId": map[string]any{"data": map[string]string{"type": "bundleIds", "id": bundleID}}}}}
	var result json.RawMessage
	return call(http.MethodPost, "bundleIdCapabilities", payload, &result)
}
