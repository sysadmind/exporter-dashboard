package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const defaultURL = "https://api.github.com/graphql"

type ghClient struct {
	token string
	url   string        // empty means defaultURL; tests override it
	wait  time.Duration // base delay between retries; zero in tests

	// Rate-limit accounting from the response headers.
	queries   int
	spent     int // points used by this run
	lastUsed  int
	reset     string // end of the hourly window lastUsed belongs to
	remaining int
	limit     int // 0 until a response has reported it
}

// track records the GraphQL points reported by a response.
func (c *ghClient) track(h http.Header) {
	c.queries++
	used, err1 := strconv.Atoi(h.Get("X-RateLimit-Used"))
	remaining, err2 := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	limit, err3 := strconv.Atoi(h.Get("X-RateLimit-Limit"))
	if err1 != nil || err2 != nil || err3 != nil {
		return
	}
	reset := h.Get("X-RateLimit-Reset")
	switch {
	case c.limit == 0:
		c.spent++ // cost of the first query is unknown; assume 1
		c.lastUsed = used
	case reset != c.reset: // a new hourly window
		c.spent += used
		c.lastUsed = used
	case used > c.lastUsed: // responses can report a slightly stale, lower count
		c.spent += used - c.lastUsed
		c.lastUsed = used
	}
	c.reset, c.remaining, c.limit = reset, remaining, limit
}

// lowOnPoints reports whether optional fetches should stop.
func (c *ghClient) lowOnPoints() bool { return c.limit > 0 && c.remaining < minRemaining }

func (c *ghClient) usage() string {
	return fmt.Sprintf("graphql: %d queries, about %d points; %d of %d left this hour", c.queries, c.spent, c.remaining, c.limit)
}

type gqlResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

func (c *ghClient) post(ctx context.Context, body []byte) (int, string, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(body))
	if err != nil {
		return 0, "", nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	hc := &http.Client{Timeout: 60 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, "", nil, err
	}
	defer resp.Body.Close()
	c.track(resp.Header)
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Status, b, err
}

func (c *ghClient) query(ctx context.Context, q string, vars map[string]any, out any) error {
	body, _ := json.Marshal(map[string]any{"query": q, "variables": vars})

	// GitHub's gateway returns 502-504 now and then on larger queries.
	var b []byte
	for attempt := 1; ; attempt++ {
		status, text, data, err := c.post(ctx, body)
		if err != nil {
			return err
		}
		if status == http.StatusOK {
			b = data
			break
		}
		if status < 502 || status > 504 || attempt == 3 {
			return fmt.Errorf("graphql: %s: %s", text, bytes.TrimSpace(data))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * c.wait):
		}
	}
	var gr gqlResponse
	if err := json.Unmarshal(b, &gr); err != nil {
		return err
	}
	if len(gr.Errors) > 0 {
		return fmt.Errorf("graphql: %s", gr.Errors[0].Message)
	}
	return json.Unmarshal(gr.Data, out)
}

var jsonUnmarshal = json.Unmarshal

// fetchAll pages through a connection until exhausted.
func fetchAll(ctx context.Context, c *ghClient, q string, vars map[string]any, parse func([]byte) (connection, error)) ([]item, error) {
	var all []item
	after := any(nil)
	for {
		v := map[string]any{"after": after}
		for k, x := range vars {
			v[k] = x
		}
		var raw json.RawMessage
		if err := c.query(ctx, q, v, &raw); err != nil {
			return nil, err
		}
		conn, err := parse(raw)
		if err != nil {
			return nil, err
		}
		all = append(all, conn.Nodes...)
		if !conn.PageInfo.HasNextPage {
			return all, nil
		}
		after = conn.PageInfo.EndCursor
	}
}

func (c *ghClient) endpoint() string {
	if c.url != "" {
		return c.url
	}
	return defaultURL
}
