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

func callInteractionsAPI(ctx context.Context, apiKey, model, inputText string) (string, int, error) {
	endpoint := "https://generativelanguage.googleapis.com/v1beta/interactions"
	reqBody := map[string]any{
		"model": model,
		"input": inputText,
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return "", 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)

	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out struct {
		Steps []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", resp.StatusCode, err
	}
	for i := len(out.Steps) - 1; i >= 0; i-- {
		st := out.Steps[i]
		if st.Type == "model_output" {
			for _, c := range st.Content {
				if strings.TrimSpace(c.Text) != "" {
					return strings.TrimSpace(c.Text), resp.StatusCode, nil
				}
			}
		}
	}
	return "", resp.StatusCode, nil
}

func generateGeminiReply(ctx context.Context, systemPrompt, userPrompt string) string {
	apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	if apiKey == "" {
		return ""
	}
	primary := strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
	if primary == "" {
		primary = "gemini-4-hydrogen"
	}
	models := []string{primary}
	if primary != "gemini-2.5-flash" {
		models = append(models, "gemini-2.5-flash")
	}

	fullInput := systemPrompt + "\n\nЗапрос:\n" + userPrompt
	for _, m := range models {
		reply, code, err := callInteractionsAPI(ctx, apiKey, m, fullInput)
		if err != nil {
			log.Printf("⚠️ Gemini (%s) error: %v", m, err)
			if code == http.StatusServiceUnavailable || code == http.StatusTooManyRequests {
				continue
			}
			return ""
		}
		if reply != "" {
			reply = strings.ReplaceAll(reply, "\n", " ")
			runes := []rune(reply)
			if len(runes) > 180 {
				reply = string(runes[:177]) + "..."
			}
			return reply
		}
	}
	return ""
}

const dotaBotSystemPrompt = "Ты — дерзкий и смешной бот-дотер (в духе Орка-комментатора) на стриме друзей в Discord. Отвечай коротко (1-2 предложения, до 150 символов), остроумно, по-русски, в дотерском стиле. Без эмодзи и без markdown, чтобы текст можно было сразу озвучить голосом."

func triggerAIDonateReply(broker *Broker, author, amount, message string) {
	if strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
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
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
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
