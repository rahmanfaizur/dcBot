package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const scoreCollName = "game_scores"

// ScoreDelta is one player's result from a finished game.
type ScoreDelta struct {
	UserID string
	Name   string
	Points int
	Won    bool
}

// ScoreRow is a leaderboard line, summed over the requested game(s).
type ScoreRow struct {
	UserID string `bson:"_id"`
	Name   string `bson:"name"`
	Points int    `bson:"points"`
	Games  int    `bson:"games"`
	Wins   int    `bson:"wins"`
}

func scoreDocID(guildID, game, userID string) string {
	return guildID + "::" + game + "::" + userID
}

// AddScores adds a finished game's results to the per-guild totals.
func (s *Store) AddScores(ctx context.Context, guildID, game string, deltas []ScoreDelta) error {
	if s == nil || s.client == nil {
		return fmt.Errorf("store is not configured")
	}
	coll := s.client.Database(databaseName).Collection(scoreCollName)
	now := time.Now().UTC()
	for _, d := range deltas {
		if d.UserID == "" {
			continue
		}
		wins := 0
		if d.Won {
			wins = 1
		}
		update := bson.M{
			"$set": bson.M{
				"guild_id":   guildID,
				"game":       game,
				"user_id":    d.UserID,
				"name":       d.Name,
				"updated_at": now,
			},
			"$inc": bson.M{"points": d.Points, "games": 1, "wins": wins},
		}
		_, err := coll.UpdateByID(ctx, scoreDocID(guildID, game, d.UserID), update, options.Update().SetUpsert(true))
		if err != nil {
			return fmt.Errorf("saving score: %w", err)
		}
	}
	return nil
}

// TopScores returns every player's totals for a guild, best first. An empty
// game sums across all games.
func (s *Store) TopScores(ctx context.Context, guildID, game string) ([]ScoreRow, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("store is not configured")
	}
	coll := s.client.Database(databaseName).Collection(scoreCollName)
	match := bson.M{"guild_id": guildID}
	if game = strings.TrimSpace(game); game != "" {
		match["game"] = game
	}
	pipeline := []bson.M{
		{"$match": match},
		{"$sort": bson.M{"updated_at": 1}},
		{"$group": bson.M{
			"_id":    "$user_id",
			"name":   bson.M{"$last": "$name"},
			"points": bson.M{"$sum": "$points"},
			"games":  bson.M{"$sum": "$games"},
			"wins":   bson.M{"$sum": "$wins"},
		}},
		{"$sort": bson.D{{Key: "points", Value: -1}, {Key: "wins", Value: -1}}},
		{"$limit": 500},
	}
	cur, err := coll.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("loading leaderboard: %w", err)
	}
	defer cur.Close(ctx)
	var rows []ScoreRow
	if err := cur.All(ctx, &rows); err != nil {
		return nil, fmt.Errorf("decoding leaderboard: %w", err)
	}
	return rows, nil
}
