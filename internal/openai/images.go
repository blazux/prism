package openai

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// projectImages bounds pixels in this request, without changing the conversation
// or its attachment references. Deduplication keeps the latest occurrence so a
// newly returned tool image remains next to its current result.
func projectImages(in []chatMsg, limit int) []chatMsg {
	out := append([]chatMsg(nil), in...)
	retained := make(map[string]bool)
	for i := len(in) - 1; i >= 0; i-- {
		parts, ok := in[i].Content.([]contentPart)
		if !ok {
			continue
		}
		keep := make([]bool, len(parts))
		duplicates, omitted := 0, 0
		for j := len(parts) - 1; j >= 0; j-- {
			part := parts[j]
			if part.Type != "image_url" || part.ImageURL == nil {
				keep[j] = true
				continue
			}
			if retained[part.ImageURL.URL] {
				duplicates++
			} else if limit > 0 && len(retained) >= limit {
				omitted++
			} else {
				retained[part.ImageURL.URL] = true
				keep[j] = true
			}
		}
		if duplicates == 0 && omitted == 0 {
			continue
		}
		projected := make([]contentPart, 0, len(parts)+1)
		for j, part := range parts {
			if keep[j] {
				projected = append(projected, part)
			}
		}
		if duplicates > 0 {
			projected = append(projected, contentPart{Type: "text", Text: fmt.Sprintf("[Omitted %d duplicate image(s): an identical image is retained later in this request.]", duplicates)})
		}
		if omitted > 0 {
			projected = append(projected, contentPart{Type: "text", Text: fmt.Sprintf("[Omitted %d earlier image(s): this model accepts at most %d images per request.]", omitted, limit)})
		}
		out[i].Content = projected
	}
	return out
}

func countImages(messages []chatMsg) int {
	count := 0
	for _, message := range messages {
		if parts, ok := message.Content.([]contentPart); ok {
			for _, part := range parts {
				if part.Type == "image_url" && part.ImageURL != nil {
					count++
				}
			}
		}
	}
	return count
}

var imageLimitPattern = regexp.MustCompile(`\bAt most ([1-9][0-9]*) image\(s\) may be provided in one prompt\b`)

// Only an explicit provider error establishes a limit. Other mentions of images,
// malformed responses, and a zero-image/text-only refusal keep their own paths.
func parseImageLimit(body []byte) (int, bool) {
	var response struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &response) != nil {
		return 0, false
	}
	match := imageLimitPattern.FindStringSubmatch(response.Error.Message)
	if len(match) != 2 {
		return 0, false
	}
	limit, err := strconv.Atoi(match[1])
	if err != nil || limit <= 0 {
		return 0, false
	}
	return limit, true
}

const imageLimitTTL = 10 * time.Minute
const imageLimitCacheSize = 256

type imageLimitEntry struct {
	limit   int
	expires time.Time
}

// Routing constructs clients on demand, so a client-local field would forget a
// discovered limit every turn. Store only hashed source/model identities.
var imageLimits = struct {
	sync.Mutex
	entries map[[32]byte]imageLimitEntry
}{entries: make(map[[32]byte]imageLimitEntry)}

func (c *Client) imageLimitKey(model string) [32]byte {
	identity, _ := json.Marshal([3]string{c.baseURL, c.apiKey, model})
	return sha256.Sum256(identity)
}

func (c *Client) getImageLimit(model string) int {
	key := c.imageLimitKey(model)
	imageLimits.Lock()
	defer imageLimits.Unlock()
	entry, ok := imageLimits.entries[key]
	if !ok {
		return 0
	}
	if !time.Now().Before(entry.expires) {
		delete(imageLimits.entries, key)
		return 0
	}
	return entry.limit
}

func (c *Client) setImageLimit(model string, limit int) {
	if limit <= 0 {
		return
	}
	key, now := c.imageLimitKey(model), time.Now()
	imageLimits.Lock()
	defer imageLimits.Unlock()
	if _, exists := imageLimits.entries[key]; !exists && len(imageLimits.entries) >= imageLimitCacheSize {
		var oldest [32]byte
		var expiration time.Time
		for candidate, entry := range imageLimits.entries {
			if !now.Before(entry.expires) {
				delete(imageLimits.entries, candidate)
				continue
			}
			if expiration.IsZero() || entry.expires.Before(expiration) {
				oldest, expiration = candidate, entry.expires
			}
		}
		if len(imageLimits.entries) >= imageLimitCacheSize {
			delete(imageLimits.entries, oldest)
		}
	}
	imageLimits.entries[key] = imageLimitEntry{limit: limit, expires: now.Add(imageLimitTTL)}
}
