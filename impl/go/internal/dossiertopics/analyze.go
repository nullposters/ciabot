package dossiertopics

import (
	"context"
	"errors"
)

type Analysis struct {
	Version int       `json:"version"`
	State   string    `json:"state"`
	Scores  []float64 `json:"scores"`
	Rank    []int     `json:"rank"`
}

func (c *Client) Ready(ctx context.Context) bool {
	var result Analysis
	return c.exchange(ctx, map[string]any{"version": protocolVersion, "operation": "status"}, &result) == nil &&
		result.Version == protocolVersion && result.State == "ready"
}

func (c *Client) Analyze(ctx context.Context, text string, topics []Topic, keys []string) (Analysis, error) {
	req := struct {
		Version   int      `json:"version"`
		Operation string   `json:"operation"`
		Text      string   `json:"text"`
		Topics    []Topic  `json:"topics"`
		Keys      []string `json:"keys"`
	}{protocolVersion, "analyze", text, append([]Topic{}, topics...), append([]string{}, keys...)}
	var result Analysis
	if err := c.exchange(ctx, req, &result); err != nil {
		return Analysis{}, err
	}
	if result.Version != protocolVersion || result.State != "ready" || len(result.Scores) != len(topics) || len(result.Rank) != len(keys) {
		return Analysis{}, errors.New("invalid topic analysis result")
	}
	seen := make([]bool, len(keys))
	for _, i := range result.Rank {
		if i < 0 || i >= len(keys) || seen[i] {
			return Analysis{}, errors.New("invalid keyword ranking")
		}
		seen[i] = true
	}
	for _, score := range result.Scores {
		if score < -1 || score > 1 {
			return Analysis{}, errors.New("invalid topic similarity")
		}
	}
	return result, nil
}
