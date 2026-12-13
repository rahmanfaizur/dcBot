package store

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	bumpConfigCollName = "bump_config"
	bumpEventCollName  = "bump_events"
)

// BumpConfig is one guild's bump reminder setup and timer state.
type BumpConfig struct {
	GuildID       string    `bson:"_id"`
	ChannelID     string    `bson:"channel_id"`
	RoleID        string    `bson:"role_id"`
	LastBumpAt    time.Time `bson:"last_bump_at,omitempty"`
	LastBumperID  string    `bson:"last_bumper_id,omitempty"`
	NextAt        time.Time `bson:"next_at,omitempty"`
	Reminded      bool      `bson:"reminded"`
	ReminderMsgID string    `bson:"reminder_msg_id,omitempty"`
	// HistoryImported is set once past bumps in the channel were counted.
	HistoryImported bool      `bson:"history_imported"`
	UpdatedAt       time.Time `bson:"updated_at"`
}

// BumpEvent is one successful bump, for the /bumps leaderboard.
type BumpEvent struct {
	GuildID string    `bson:"guild_id"`
	UserID  string    `bson:"user_id"`
	Name    string    `bson:"name"`
	At      time.Time `bson:"at"`
	MsgID   string    `bson:"msg_id"`
}

// BumpCount is a leaderboard line.
type BumpCount struct {
	UserID string `bson:"_id"`
	Name   string `bson:"name"`
	Count  int    `bson:"count"`
}

func (s *Store) bumpColl(name string) (*mongo.Collection, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("store is not configured")
	}
	return s.client.Database(databaseName).Collection(name), nil
}

// SaveBumpConfig upserts a guild's bump reminder state.
func (s *Store) SaveBumpConfig(ctx context.Context, cfg BumpConfig) error {
	coll, err := s.bumpColl(bumpConfigCollName)
	if err != nil {
		return err
	}
	cfg.UpdatedAt = time.Now().UTC()
	_, err = coll.ReplaceOne(ctx, bson.M{"_id": cfg.GuildID}, cfg, options.Replace().SetUpsert(true))
	if err != nil {
		return fmt.Errorf("saving bump config: %w", err)
	}
	return nil
}

// BumpConfigs returns every configured guild.
func (s *Store) BumpConfigs(ctx context.Context) ([]BumpConfig, error) {
	coll, err := s.bumpColl(bumpConfigCollName)
	if err != nil {
		return nil, err
	}
	cur, err := coll.Find(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("loading bump configs: %w", err)
	}
	defer cur.Close(ctx)
	var out []BumpConfig
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("decoding bump configs: %w", err)
	}
	return out, nil
}

// AddBumpEvent records a successful bump once per Disboard message.
func (s *Store) AddBumpEvent(ctx context.Context, ev BumpEvent) error {
	coll, err := s.bumpColl(bumpEventCollName)
	if err != nil {
		return err
	}
	_, err = coll.UpdateOne(ctx,
		bson.M{"guild_id": ev.GuildID, "msg_id": ev.MsgID},
		bson.M{"$setOnInsert": ev},
		options.Update().SetUpsert(true))
	if err != nil {
		return fmt.Errorf("saving bump event: %w", err)
	}
	return nil
}

// TopBumpers counts bumps per user since a time (zero = all time), best first.
func (s *Store) TopBumpers(ctx context.Context, guildID string, since time.Time, limit int) ([]BumpCount, error) {
	coll, err := s.bumpColl(bumpEventCollName)
	if err != nil {
		return nil, err
	}
	match := bson.M{"guild_id": guildID}
	if !since.IsZero() {
		match["at"] = bson.M{"$gte": since}
	}
	pipeline := []bson.M{
		{"$match": match},
		{"$sort": bson.M{"at": 1}},
		{"$group": bson.M{"_id": "$user_id", "name": bson.M{"$last": "$name"}, "count": bson.M{"$sum": 1}}},
		{"$sort": bson.D{{Key: "count", Value: -1}, {Key: "name", Value: 1}}},
		{"$limit": limit},
	}
	cur, err := coll.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("loading bump leaderboard: %w", err)
	}
	defer cur.Close(ctx)
	var out []BumpCount
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("decoding bump leaderboard: %w", err)
	}
	return out, nil
}
