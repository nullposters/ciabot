package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/disgoorg/snowflake/v2"
)

// RAADS-R scores (spec section 12): one self-reported total per person per server. Scores stay
// out of logs, so no error here says whose score it was or what it is.

// MaxRaadsScore is the highest RAADS-R total; the lowest is 0.
const MaxRaadsScore = 240

// ErrRaadsScore is returned for a score that isn't from 0 through MaxRaadsScore.
var ErrRaadsScore = fmt.Errorf("a RAADS-R score must be from 0 to %d", MaxRaadsScore)

// RaadsScore is one person's saved score in a server.
type RaadsScore struct {
	UserID snowflake.ID
	Score  int
}

// SetRaads saves someone's score in a server, replacing the one before.
func (s *Store) SetRaads(ctx context.Context, guildID, userID snowflake.ID, score int) error {
	defer s.changing(ctx)()
	if err := putRaads(ctx, s.db, guildID, []RaadsScore{{UserID: userID, Score: score}}); err != nil {
		return err
	}
	s.notify(ctx, guildID, Change{Kind: ChangeRaads, User: userID})
	return nil
}

// Raads returns someone's score in a server, or ErrNotFound.
func (s *Store) Raads(ctx context.Context, guildID, userID snowflake.ID) (int, error) {
	var score int
	err := s.db.QueryRowContext(ctx, "SELECT score FROM raads_scores WHERE guild_id = ? AND user_id = ?",
		int64(guildID), int64(userID)).Scan(&score)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("RAADS-R score: %w", err)
	}
	return score, nil
}

// DeleteRaads deletes someone's score in a server, or returns ErrNotFound if they had none.
func (s *Store) DeleteRaads(ctx context.Context, guildID, userID snowflake.ID) error {
	defer s.changing(ctx)()
	res, err := s.db.ExecContext(ctx, "DELETE FROM raads_scores WHERE guild_id = ? AND user_id = ?", int64(guildID), int64(userID))
	if err != nil {
		return fmt.Errorf("delete RAADS-R score: %w", err)
	}
	if err := requireRow(res, "delete RAADS-R score"); err != nil {
		return err
	}
	s.notify(ctx, guildID, Change{Kind: ChangeRaads, User: userID})
	return nil
}

// RaadsScores returns every score in a server, ordered by user ID.
func (s *Store) RaadsScores(ctx context.Context, guildID snowflake.ID) ([]RaadsScore, error) {
	return raadsScores(ctx, s.db, guildID)
}

func raadsScores(ctx context.Context, db querier, guildID snowflake.ID) ([]RaadsScore, error) {
	return listRaads(ctx, db, "SELECT user_id, score FROM raads_scores WHERE guild_id = ? ORDER BY user_id", int64(guildID))
}

// RaadsLeaderboard returns a server's n highest scores; ties go to the lower user ID (spec
// section 12.1).
func (s *Store) RaadsLeaderboard(ctx context.Context, guildID snowflake.ID, n int) ([]RaadsScore, error) {
	return listRaads(ctx, s.db, `
		SELECT user_id, score FROM raads_scores WHERE guild_id = ?
		ORDER BY score DESC, user_id ASC LIMIT ?`, int64(guildID), n)
}

// replaceRaads makes the server's scores exactly these, deleting everyone else's.
func replaceRaads(ctx context.Context, tx execer, guildID snowflake.ID, scores []RaadsScore) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM raads_scores WHERE guild_id = ?", int64(guildID)); err != nil {
		return fmt.Errorf("replace RAADS-R scores: %w", err)
	}
	return putRaads(ctx, tx, guildID, scores)
}

// putRaads saves these scores and leaves everyone else's.
func putRaads(ctx context.Context, db execer, guildID snowflake.ID, scores []RaadsScore) error {
	for _, r := range scores {
		if r.Score < 0 || r.Score > MaxRaadsScore {
			return ErrRaadsScore
		}
		_, err := db.ExecContext(ctx, `
			INSERT INTO raads_scores (guild_id, user_id, score) VALUES (?, ?, ?)
			ON CONFLICT (guild_id, user_id) DO UPDATE SET score = excluded.score`,
			int64(guildID), int64(r.UserID), r.Score)
		if err != nil {
			return fmt.Errorf("save RAADS-R score: %w", err)
		}
	}
	return nil
}

func listRaads(ctx context.Context, db querier, query string, args ...any) ([]RaadsScore, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list RAADS-R scores: %w", err)
	}
	defer rows.Close()
	out := []RaadsScore{}
	for rows.Next() {
		var (
			id int64
			r  RaadsScore
		)
		if err := rows.Scan(&id, &r.Score); err != nil {
			return nil, fmt.Errorf("list RAADS-R scores: %w", err)
		}
		r.UserID = snowflake.ID(id)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list RAADS-R scores: %w", err)
	}
	return out, nil
}
