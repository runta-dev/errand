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
	"net/url"
	"os"
	"path/filepath"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	platform := os.Getenv("FENNEC_PROVISION_PLATFORM")
	if platform != "" && platform != "macos" && platform != "ios" {
		return fmt.Errorf("unsupported provisioning platform")
	}
	if platform == "ios" && os.Getenv("FENNEC_ENABLE_FOCUS") == "true" {
		return fmt.Errorf("Focus provisioning is macOS-only")
	}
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
	if certificateID := os.Getenv("FENNEC_PROFILE_CERTIFICATE_ID"); certificateID != "" {
		if os.Getenv("FENNEC_CERTIFICATE_CSR_BASE64") != "" {
			return fmt.Errorf("certificate and profile creation must be separate requests")
		}
		return createMacDevelopmentProfile(token, certificateID, os.Getenv("FENNEC_PROFILE_DEVICES_JSON"))
	}
	if csr := os.Getenv("FENNEC_CERTIFICATE_CSR_BASE64"); csr != "" {
		return createDevelopmentCertificate(token, csr)
	}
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

func createMacDevelopmentProfile(token, certificateID, devicesJSON string) error {
	identifier, platform, profileType := "com.runta.fennec", "MAC_OS", "MAC_APP_DEVELOPMENT"
	if os.Getenv("FENNEC_PROVISION_PLATFORM") == "ios" {
		identifier, platform, profileType = "com.runta.fennec.ios", "IOS", "IOS_APP_DEVELOPMENT"
	}
	var requested []struct {
		Name string `json:"name"`
		UDID string `json:"udid"`
	}
	if err := json.Unmarshal([]byte(devicesJSON), &requested); err != nil {
		return err
	}
	if len(requested) == 0 {
		return fmt.Errorf("at least one device is required")
	}
	for _, device := range requested {
		if device.Name == "" || device.UDID == "" {
			return fmt.Errorf("device name and UDID are required")
		}
	}
	call := func(method, path string, payload any, target any) error {
		var body io.Reader
		if payload != nil {
			encoded, err := json.Marshal(payload)
			if err != nil {
				return err
			}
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
				return err
			}
			for _, problem := range failure.Errors {
				fmt.Printf("%s: %s — %s\n", problem.Code, problem.Title, problem.Detail)
			}
			return fmt.Errorf("Apple rejected profile provisioning; no certificate or profile was revoked")
		}
		return json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(target)
	}
	var identifiers struct {
		Data []struct {
			ID         string
			Attributes struct{ Identifier string }
		}
	}
	if err := call(http.MethodGet, "bundleIds?filter[identifier]="+identifier, nil, &identifiers); err != nil {
		return err
	}
	bundleID := ""
	for _, item := range identifiers.Data {
		if item.Attributes.Identifier == identifier {
			bundleID = item.ID
		}
	}
	if bundleID == "" {
		return fmt.Errorf("bundle ID %s not found", identifier)
	}
	var capabilities struct {
		Data []struct {
			Attributes struct{ CapabilityType string }
		}
	}
	if err := call(http.MethodGet, "bundleIds/"+bundleID+"/bundleIdCapabilities", nil, &capabilities); err != nil {
		return err
	}
	focusEnabled := false
	for _, item := range capabilities.Data {
		focusEnabled = focusEnabled || item.Attributes.CapabilityType == "USERNOTIFICATIONS_COMMUNICATION"
	}
	if platform == "MAC_OS" && !focusEnabled {
		return fmt.Errorf("Desktop communication capability is not enabled")
	}
	devices := []map[string]string{}
	for _, device := range requested {
		var existing struct {
			Data []struct {
				ID         string
				Attributes struct{ Udid, Platform, Status string }
			}
		}
		if err := call(http.MethodGet, "devices?filter[udid]="+url.QueryEscape(device.UDID), nil, &existing); err != nil {
			return err
		}
		deviceID := ""
		for _, item := range existing.Data {
			if item.Attributes.Udid == device.UDID && item.Attributes.Platform == platform && item.Attributes.Status == "ENABLED" {
				deviceID = item.ID
			}
		}
		if deviceID == "" {
			var created struct{ Data struct{ ID string } }
			payload := map[string]any{"data": map[string]any{"type": "devices", "attributes": map[string]string{"name": device.Name, "udid": device.UDID, "platform": platform}}}
			if err := call(http.MethodPost, "devices", payload, &created); err != nil {
				return err
			}
			deviceID = created.Data.ID
		}
		devices = append(devices, map[string]string{"type": "devices", "id": deviceID})
	}
	var created struct {
		Data struct {
			ID         string
			Attributes struct{ ProfileContent, ProfileState string }
		}
	}
	payload := map[string]any{"data": map[string]any{"type": "profiles", "attributes": map[string]string{"name": "Fennec " + platform + " Development " + time.Now().Format("20060102-150405"), "profileType": profileType}, "relationships": map[string]any{
		"bundleId":     map[string]any{"data": map[string]string{"type": "bundleIds", "id": bundleID}},
		"certificates": map[string]any{"data": []map[string]string{{"type": "certificates", "id": certificateID}}},
		"devices":      map[string]any{"data": devices},
	}}}
	if err := call(http.MethodPost, "profiles", payload, &created); err != nil {
		return err
	}
	if created.Data.Attributes.ProfileState != "ACTIVE" {
		return fmt.Errorf("created profile is not active")
	}
	profile, err := base64.StdEncoding.DecodeString(created.Data.Attributes.ProfileContent)
	if err != nil {
		return err
	}
	if err := os.MkdirAll("focus-provisioning", 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join("focus-provisioning", "development.provisionprofile"), profile, 0600); err != nil {
		return err
	}
	fmt.Printf("Created %s development profile: id=%s state=%s\n", platform, created.Data.ID, created.Data.Attributes.ProfileState)
	return nil
}

func createDevelopmentCertificate(token, encodedCSR string) error {
	certificateType := "MAC_APP_DEVELOPMENT"
	if os.Getenv("FENNEC_PROVISION_PLATFORM") == "ios" {
		certificateType = "DEVELOPMENT"
	}
	csrPEM, err := base64.StdEncoding.DecodeString(encodedCSR)
	if err != nil {
		return fmt.Errorf("decode public CSR: %w", err)
	}
	block, _ := pem.Decode(csrPEM)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return fmt.Errorf("expected a public certificate request")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return err
	}
	if err := csr.CheckSignature(); err != nil {
		return err
	}
	type certificate struct {
		ID         string `json:"id"`
		Attributes struct {
			CertificateContent string `json:"certificateContent"`
			CertificateType    string `json:"certificateType"`
		} `json:"attributes"`
	}
	call := func(method, path string, payload any, target any) error {
		var body io.Reader
		if payload != nil {
			encoded, err := json.Marshal(payload)
			if err != nil {
				return err
			}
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
				return err
			}
			for _, problem := range failure.Errors {
				fmt.Printf("%s: %s — %s\n", problem.Code, problem.Title, problem.Detail)
			}
			return fmt.Errorf("Apple rejected certificate request; no existing certificates were revoked")
		}
		return json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(target)
	}
	save := func(item certificate) error {
		der, err := base64.StdEncoding.DecodeString(item.Attributes.CertificateContent)
		if err != nil {
			return err
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return err
		}
		if !bytes.Equal(parsed.RawSubjectPublicKeyInfo, csr.RawSubjectPublicKeyInfo) {
			return fmt.Errorf("certificate public key does not match CSR")
		}
		if err := os.MkdirAll("focus-provisioning", 0700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join("focus-provisioning", "development.cer"), der, 0600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join("focus-provisioning", "certificate-id.txt"), []byte(item.ID+"\n"), 0600); err != nil {
			return err
		}
		fmt.Printf("Development certificate: id=%s type=%s expires=%s\n", item.ID, item.Attributes.CertificateType, parsed.NotAfter.Format(time.RFC3339))
		return nil
	}
	var existing struct{ Data []certificate }
	if err := call(http.MethodGet, "certificates?limit=200", nil, &existing); err != nil {
		return err
	}
	for _, item := range existing.Data {
		der, err := base64.StdEncoding.DecodeString(item.Attributes.CertificateContent)
		if err != nil {
			continue
		}
		parsed, err := x509.ParseCertificate(der)
		if err == nil && bytes.Equal(parsed.RawSubjectPublicKeyInfo, csr.RawSubjectPublicKeyInfo) && time.Now().Before(parsed.NotAfter) && item.Attributes.CertificateType == certificateType {
			return save(item)
		}
	}
	var created struct{ Data certificate }
	payload := map[string]any{"data": map[string]any{"type": "certificates", "attributes": map[string]string{"certificateType": certificateType, "csrContent": string(csrPEM)}}}
	if err := call(http.MethodPost, "certificates", payload, &created); err != nil {
		return err
	}
	return save(created.Data)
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
