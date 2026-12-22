package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

func generateGeminiReply(ctx context.Context, systemPrompt, userPrompt string) string {
	apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	if apiKey == "" {
		return ""
	}
	model := strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
	if model == "" {
		model = "gemini-2.5-flash"
	}

	var endpoint string
	if strings.HasPrefix(apiKey, "AIza") {
		endpoint = fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent?key=%s", model, apiKey)
	} else {
		endpoint = fmt.Sprintf("https://aiplatform.googleapis.com/v1/publishers/google/models/%s:generateContent?key=%s", model, apiKey)
	}

	reqBody := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]string{{"text": systemPrompt}},
		},
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": []map[string]string{{"text": userPrompt}},
			},
		},
		"generationConfig": map[string]any{
			"temperature":     0.9,
			"maxOutputTokens": 120,
		},
	}

	raw, err := json.Marshal(reqBody)
	if err != nil {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("⚠️ Gemini API request error: %v", err)
		return ""
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		log.Printf("⚠️ Gemini API status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		return ""
	}

	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		log.Printf("⚠️ Gemini JSON parse error: %v", err)
		return ""
	}
	if len(out.Candidates) == 0 || len(out.Candidates[0].Content.Parts) == 0 {
		return ""
	}
	reply := strings.TrimSpace(out.Candidates[0].Content.Parts[0].Text)
	reply = strings.ReplaceAll(reply, "\n", " ")
	runes := []rune(reply)
	if len(runes) > 180 {
		reply = string(runes[:177]) + "..."
	}
	return reply
}

const dotaBotSystemPrompt = "Ты — дерзкий и смешной бот-дотер (в духе Орка-комментатора) на стриме друзей в Discord. Отвечай коротко (1-2 предложения, до 150 символов), остроумно, по-русски, в дотерском стиле. Без эмодзи и без markdown, чтобы текст можно было сразу озвучить голосом."

func triggerAIDonateReply(broker *Broker, author, amount, message string) {
	if strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
		defer cancel()
		prompt := fmt.Sprintf("Зритель %s задонатил %s ₿ с сообщением: %q. Прокомментируй это коротко и смешно!", author, amount, message)
		reply := generateGeminiReply(ctx, dotaBotSystemPrompt, prompt)
		if reply == "" {
			return
		}
		broker.Publish(DonateEvent{
			Type:    "chat",
			ID:      randomHex(6),
			Name:    "🤖 Бот-Дотер",
			Message: reply,
		})
		broker.Publish(DonateEvent{
			Type:       "donate",
			ID:         randomHex(6),
			Name:       "Бот-Дотер",
			Amount:     "0",
			Message:    reply,
			SoundKey:   "none",
			DurationMs: 5000,
		})
	}()
}

func isBotMentioned(msg string) bool {
	low := strings.ToLower(strings.TrimSpace(msg))
	return strings.HasPrefix(low, "@бот") ||
		strings.HasPrefix(low, "!бот") ||
		strings.HasPrefix(low, "!ai") ||
		strings.HasPrefix(low, "бот ") ||
		strings.HasPrefix(low, "бот,") ||
		strings.Contains(low, "@бот")
}

func triggerAIChatReply(broker *Broker, author, message string) {
	if strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) == "" || !isBotMentioned(message) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
		defer cancel()
		prompt := fmt.Sprintf("Зритель %s написал в чат: %q. Ответь ему коротко в стиле дотера!", author, message)
		reply := generateGeminiReply(ctx, dotaBotSystemPrompt, prompt)
		if reply == "" {
			return
		}
		broker.Publish(DonateEvent{
			Type:    "chat",
			ID:      randomHex(6),
			Name:    "🤖 Бот-Дотер",
			Message: reply,
		})
	}()
}
