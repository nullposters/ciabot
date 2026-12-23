// Package dossiertopics scores dossier interests through a local MiniLM worker.
package dossiertopics

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/nullposters/ciabot/impl/go/internal/match"
)

const (
	protocolVersion = 1
	scoreTimeout    = 2 * time.Second // for Score; the other requests get their caller's
	maxRequestBytes = 512 * 1024
	maxReplyBytes   = 16 * 1024
)

type State string

const (
	Match       State = "match"
	NoMatch     State = "no_match"
	Unscorable  State = "unscorable"
	Unavailable State = "unavailable"
)

// Topic names a category and supplies examples. Ties go to the first topic.
type Topic struct {
	Name     string   `json:"name"`
	Examples []string `json:"examples"`
}

type Result struct {
	State      State   `json:"state"`
	Topic      string  `json:"topic,omitempty"`
	Similarity float64 `json:"similarity,omitempty"`
}

type request struct {
	Version   int     `json:"version"`
	Text      string  `json:"text"`
	Topics    []Topic `json:"topics"`
	Threshold float64 `json:"threshold"`
}

type response struct {
	Version int `json:"version"`
	Result
}

// Client uses one Unix socket connection per request.
type Client struct {
	socketPath string
}

func NewClient(socketPath string) *Client {
	return &Client{socketPath: socketPath}
}

var word = regexp.MustCompile(`[\p{L}\p{Nd}][\p{L}\p{Nd}\p{M}_]*(?:['’-][\p{L}\p{Nd}][\p{L}\p{Nd}\p{M}_]*)*`)

// Score strips protected Discord spans before sending text to the worker.
// Its errors never contain text supplied for scoring.
func (c *Client) Score(ctx context.Context, text string, topics []Topic, threshold float64) (Result, error) {
	words := word.FindAllString(match.Mask(text), -1)
	if len(words) < 2 || len(topics) == 0 {
		return Result{State: Unscorable}, nil
	}
	if threshold < 0 || threshold > 1 || math.IsNaN(threshold) {
		return Result{State: Unavailable}, errors.New("dossier topic threshold must be between zero and one")
	}
	req := request{Version: protocolVersion, Text: strings.Join(words, " "), Topics: topics, Threshold: threshold}
	ctx, cancel := context.WithTimeout(ctx, scoreTimeout)
	defer cancel()
	var res response
	if err := c.exchange(ctx, req, &res); err != nil {
		return Result{State: Unavailable}, err
	}
	if res.Version != protocolVersion {
		return Result{State: Unavailable}, errors.New("invalid dossier scorer reply")
	}
	switch res.State {
	case Match:
		if res.Similarity >= threshold && res.Similarity <= 1 {
			for _, topic := range topics {
				if topic.Name == res.Topic {
					return res.Result, nil
				}
			}
		}
	case NoMatch, Unscorable:
		if res.Topic == "" {
			return res.Result, nil
		}
	case Unavailable:
		return Result{State: Unavailable}, errors.New("dossier scorer could not score the request")
	}
	return Result{State: Unavailable}, errors.New("unexpected dossier scorer result")
}

// exchange sends one request and reads its reply. ctx should have a deadline.
func (c *Client) exchange(ctx context.Context, req any, result any) error {
	data, err := json.Marshal(req)
	if err != nil || len(data) >= maxRequestBytes {
		return errors.New("dossier score request is too large")
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		return fmt.Errorf("connect to dossier scorer: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("send dossier score request: %w", err)
	}

	reply := bufio.NewScanner(conn)
	reply.Buffer(make([]byte, maxReplyBytes), maxReplyBytes)
	if !reply.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("missing or unreadable dossier scorer reply")
	}
	return json.Unmarshal(reply.Bytes(), result)
}
