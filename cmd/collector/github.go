package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

const defaultURL = "https://api.github.com/graphql"

type ghClient struct {
	token string
	url   string // empty means defaultURL; tests override it
}

type gqlResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

func (c *ghClient) query(ctx context.Context, q string, vars map[string]any, out any) error {
	body, _ := json.Marshal(map[string]any{"query": q, "variables": vars})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	hc := &http.Client{Timeout: 60 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("graphql: %s: %s", resp.Status, bytes.TrimSpace(b))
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
