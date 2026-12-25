package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

//go:embed lumo-prod-2.pub.asc
var lumoProdKeyArmor string

func requestAD(requestID string) string  { return "lumo.request." + requestID + ".turn" }
func responseAD(requestID string) string { return "lumo.response." + requestID + ".chunk" }

type u2lEncryption struct {
	requestID string
	key       [32]byte
}

func newU2LEncryption() (*u2lEncryption, error) {
	e := &u2lEncryption{}
	if _, err := rand.Read(e.key[:]); err != nil {
		return nil, err
	}
	id, err := newRequestID()
	if err != nil {
		return nil, err
	}
	e.requestID = id
	return e, nil
}

func (e *u2lEncryption) encryptTurn(plaintext []byte) (string, error) {
	return encryptAesGcm(e.key[:], plaintext, requestAD(e.requestID))
}

func (e *u2lEncryption) decryptChunk(b64 string) ([]byte, error) {
	return decryptAesGcm(e.key[:], b64, responseAD(e.requestID))
}

func (e *u2lEncryption) encryptedRequestKey() (string, error) {
	entity, err := loadLumoKey()
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	plaintext, err := openpgp.Encrypt(&buf, []*openpgp.Entity{entity}, nil, nil, &packet.Config{})
	if err != nil {
		return "", fmt.Errorf("pgp encrypt: %w", err)
	}
	if _, err := plaintext.Write(e.key[:]); err != nil {
		return "", err
	}
	if err := plaintext.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func loadLumoKey() (*openpgp.Entity, error) {
	el, err := openpgp.ReadArmoredKeyRing(bytes.NewReader([]byte(lumoProdKeyArmor)))
	if err != nil {
		return nil, fmt.Errorf("could not read the Lumo production key: %w", err)
	}
	if len(el) == 0 {
		return nil, errors.New("the Lumo production key ring is empty")
	}
	return el[0], nil
}

func encryptAesGcm(key, plaintext []byte, ad string) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, iv, plaintext, []byte(ad))
	return base64.StdEncoding.EncodeToString(append(iv, sealed...)), nil
}

func decryptAesGcm(key []byte, b64, ad string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("ciphertext is not base64: %w", err)
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("ciphertext truncated")
	}
	iv, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	return gcm.Open(nil, iv, ct, []byte(ad))
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func newRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func parseDataURL(url string) (payload string, ok bool) {
	rest, found := strings.CutPrefix(url, "data:")
	if !found {
		return "", false
	}
	_, payload, found = strings.Cut(rest, ";base64,")
	return payload, found
}

func encryptU2LRequest(raw []byte, enc *u2lEncryption) ([]byte, error) {
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("invalid request body: %w", err)
	}
	messages, ok := body["messages"].([]any)
	if !ok {
		return nil, errors.New("request has no messages array")
	}
	flat := make([]any, 0, len(messages))
	for i, mAny := range messages {
		m, ok := mAny.(map[string]any)
		if !ok {
			continue
		}
		converted, err := convertMessageU2L(m, enc)
		if err != nil {
			return nil, fmt.Errorf("message %d: %w", i, err)
		}
		if extra, isMulti := converted["__multi__"].([]map[string]any); isMulti {
			for _, one := range extra {
				flat = append(flat, one)
			}
			continue
		}
		flat = append(flat, converted)
	}
	body["messages"] = flat
	keyB64, err := enc.encryptedRequestKey()
	if err != nil {
		return nil, fmt.Errorf("could not wrap the request key: %w", err)
	}
	lumo, _ := body["lumo"].(map[string]any)
	if lumo == nil {
		lumo = map[string]any{}
	}
	lumo["request_key"] = keyB64
	lumo["request_id"] = enc.requestID
	body["lumo"] = lumo
	return json.Marshal(body)
}

func convertMessageU2L(m map[string]any, enc *u2lEncryption) (map[string]any, error) {
	role, _ := m["role"].(string)
	switch role {
	case "system", "developer":
		return textMessageU2L("system", m, enc)
	case "user":
		return userMessageU2L(m, enc)
	case "assistant":
		return assistantMessageU2L(m, enc)
	case "tool":
		content, _, err := messageTextU2L(m, enc)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"role": "tool", "content": content, "encrypted": true}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported message role %q", role)
	}
}

func messageTextU2L(m map[string]any, enc *u2lEncryption) (string, bool, error) {
	alreadyEnc, _ := m["encrypted"].(bool)
	if alreadyEnc {
		return "", false, errors.New("message arrives pre-encrypted, but its per-request key is gone; send plaintext over loopback")
	}
	content := m["content"]
	switch c := content.(type) {
	case string:
		ct, err := enc.encryptTurn([]byte(c))
		if err != nil {
			return "", false, err
		}
		return ct, true, nil
	case []any:
		texts, images, err := partsOfMessage(m, enc)
		if err != nil {
			return "", false, err
		}
		if len(images) > 0 {
			return "", false, errors.New("image parts outside a user message are not supported")
		}
		return strings.Join(texts, "\n"), true, nil
	case nil:
		return "", true, nil
	default:
		return "", false, fmt.Errorf("unsupported content type %T", content)
	}
}

func textMessageU2L(role string, m map[string]any, enc *u2lEncryption) (map[string]any, error) {
	content, _, err := messageTextU2L(m, enc)
	if err != nil {
		return nil, err
	}
	if content == "" {
		return map[string]any{"role": role}, nil
	}
	return map[string]any{"role": role, "content": content, "encrypted": true}, nil
}

func userMessageU2L(m map[string]any, enc *u2lEncryption) (map[string]any, error) {
	switch content := m["content"].(type) {
	case string:
		if content == "" {
			return map[string]any{"role": "user", "content": content}, nil
		}
		ct, err := enc.encryptTurn([]byte(content))
		if err != nil {
			return nil, err
		}
		return map[string]any{"role": "user", "content": ct, "encrypted": true}, nil
	case []any:
		return userPartsU2L(content, enc)
	default:
		return nil, fmt.Errorf("unsupported user content type %T", content)
	}
}

func partsToUserContent(parts []any, enc *u2lEncryption) ([]any, error) {
	out := make([]any, 0, len(parts))
	for _, pAny := range parts {
		p, ok := pAny.(map[string]any)
		if !ok {
			return nil, errors.New("malformed content part")
		}
		pt, _ := p["type"].(string)
		switch {
		case pt == "text" || p["text"] != nil && pt == "":
			text, _ := p["text"].(string)
			if text == "" {
				continue
			}
			ct, err := enc.encryptTurn([]byte(text))
			if err != nil {
				return nil, err
			}
			out = append(out, map[string]any{"type": "text", "text": ct, "encrypted": true})
		case pt == "image_url":
			iu, _ := p["image_url"].(map[string]any)
			urlStr, _ := iu["url"].(string)
			payload, ok := parseDataURL(urlStr)
			if !ok {
				return nil, errors.New("image_url must be a data URL")
			}
			imgBytes, err := base64.StdEncoding.DecodeString(payload)
			if err != nil {
				return nil, fmt.Errorf("image payload is not base64: %w", err)
			}
			ct, err := enc.encryptTurn(imgBytes)
			if err != nil {
				return nil, err
			}
			out = append(out, map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url":       "data:application/octet-stream;base64," + ct,
					"encrypted": true,
				},
			})
		default:
			return nil, fmt.Errorf("unsupported content part type %q", pt)
		}
	}
	return out, nil
}

func userPartsU2L(parts []any, enc *u2lEncryption) (map[string]any, error) {
	out, err := partsToUserContent(parts, enc)
	if err != nil {
		return nil, err
	}
	return map[string]any{"role": "user", "content": out, "encrypted": true}, nil
}

func partsOfMessage(m map[string]any, enc *u2lEncryption) ([]string, []string, error) {
	parts, _ := m["content"].([]any)
	var texts, images []string
	for _, pAny := range parts {
		p, ok := pAny.(map[string]any)
		if !ok {
			continue
		}
		switch p["type"] {
		case "text", nil:
			text, _ := p["text"].(string)
			if text == "" {
				continue
			}
			if flagged, _ := p["encrypted"].(bool); flagged {
				return nil, nil, errors.New("pre-encrypted part without its key; send plaintext over loopback")
			}
			texts = append(texts, text)
		case "image_url":
			iu, _ := p["image_url"].(map[string]any)
			urlStr, _ := iu["url"].(string)
			if payload, ok := parseDataURL(urlStr); ok {
				images = append(images, payload)
			}
		}
	}
	return texts, images, nil
}

func assistantMessageU2L(m map[string]any, enc *u2lEncryption) (map[string]any, error) {
	hasText := assistantHasText(m)
	content, _, err := messageTextU2L(m, enc)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	if hasText {
		out = append(out, map[string]any{"role": "assistant", "content": content, "encrypted": true})
	}
	tcs, _ := m["tool_calls"].([]any)
	for _, tcAny := range tcs {
		tc, ok := tcAny.(map[string]any)
		if !ok {
			continue
		}
		id, _ := tc["id"].(string)
		fn, _ := tc["function"].(map[string]any)
		name, _ := fn["name"].(string)
		argsRaw, _ := fn["arguments"].(string)
		var args any
		if json.Unmarshal([]byte(argsRaw), &args) != nil {
			args = argsRaw
		}
		canonical, err := json.Marshal(map[string]any{"id": id, "name": name, "arguments": args})
		if err != nil {
			return nil, err
		}
		ct, err := enc.encryptTurn(canonical)
		if err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"role": "lumo_tool_call", "content": ct, "encrypted": true})
	}
	if len(out) == 0 {
		return nil, errors.New("assistant message has neither content nor tool calls")
	}
	if len(out) == 1 {
		return out[0], nil
	}
	return map[string]any{"__multi__": out}, nil
}

func decryptLumoDelta(data []byte, enc *u2lEncryption) ([]byte, error) {
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	changed := false
	choices, _ := v["choices"].([]any)
	for _, cAny := range choices {
		c, ok := cAny.(map[string]any)
		if !ok {
			continue
		}
		delta, _ := c["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		encFlag, _ := delta["encrypted"].(bool)
		if !encFlag {
			continue
		}
		for _, field := range []string{"content", "reasoning_content", "reasoning"} {
			s, ok := delta[field].(string)
			if !ok || s == "" {
				continue
			}
			plain, err := enc.decryptChunk(s)
			if err != nil {
				return nil, fmt.Errorf("could not decrypt an upstream chunk: %w", err)
			}
			delta[field] = string(plain)
			changed = true
		}
		delete(delta, "encrypted")
	}
	if !changed {
		return data, nil
	}
	return json.Marshal(v)
}

func assistantHasText(m map[string]any) bool {
	switch c := m["content"].(type) {
	case string:
		return c != ""
	case []any:
		for _, pAny := range c {
			p, ok := pAny.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := p["text"].(string); t != "" {
				return true
			}
		}
	}
	return false
}
