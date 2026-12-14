package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	confessConfigCollName = "confess_config"
	confessionCollName    = "confessions"
	confessBlockCollName  = "confess_blocks"
)

// Confession kinds and statuses.
const (
	ConfessKindPost  = "confession"
	ConfessKindReply = "reply"

	ConfessHeld     = "held"
	ConfessPosted   = "posted"
	ConfessRejected = "rejected"
	ConfessDeleted  = "deleted"
)

// ErrNotFound is returned when a looked-up document doesn't exist.
var ErrNotFound = errors.New("not found")

// ConfessConfig is one guild's confession setup.
type ConfessConfig struct {
	GuildID      string    `bson:"_id"`
	ChannelID    string    `bson:"channel_id"`
	LogChannelID string    `bson:"log_channel_id"`
	RevealRoleID string    `bson:"reveal_role_id"`
	ReaderRoleID string    `bson:"reader_role_id,omitempty"`
	CooldownMin  int       `bson:"cooldown_min"`
	MinDays      int       `bson:"min_days"`
	Counter      int       `bson:"counter"`
	UpdatedAt    time.Time `bson:"updated_at"`
}

// Confession is one anonymous post or anonymous reply. AuthorID is only ever
// shown through a logged reveal.
type Confession struct {
	ID        primitive.ObjectID `bson:"_id,omitempty"`
	GuildID   string             `bson:"guild_id"`
	Kind      string             `bson:"kind"`
	Num       int                `bson:"num,omitempty"`  // confession number; for replies, the parent's
	Anon      int                `bson:"anon,omitempty"` // replies: "Anonymous #n" in the thread
	AuthorID  string             `bson:"author_id"`
	Text      string             `bson:"text"`
	Status    string             `bson:"status"`
	HoldWhy   string             `bson:"hold_why,omitempty"`
	MsgID     string             `bson:"msg_id,omitempty"`
	ThreadID  string             `bson:"thread_id,omitempty"`
	Repliers  []string           `bson:"repliers,omitempty"`  // posts: reply authors in "Anonymous #n" order
	Reporters []string           `bson:"reporters,omitempty"` // users who pressed Report
	CreatedAt time.Time          `bson:"created_at"`
}

func (s *Store) confessColl(name string) (*mongo.Collection, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("store is not configured")
	}
	return s.client.Database(databaseName).Collection(name), nil
}

// EnsureConfessIndexes creates the confession lookup indexes (idempotent).
func (s *Store) EnsureConfessIndexes(ctx context.Context) error {
	coll, err := s.confessColl(confessionCollName)
	if err != nil {
		return err
	}
	_, err = coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "guild_id", Value: 1}, {Key: "kind", Value: 1}, {Key: "num", Value: 1}, {Key: "anon", Value: 1}}},
		{Keys: bson.D{{Key: "guild_id", Value: 1}, {Key: "author_id", Value: 1}, {Key: "created_at", Value: -1}}},
	})
	return err
}

// ConfessConfigFor returns a guild's setup, or ErrNotFound.
func (s *Store) ConfessConfigFor(ctx context.Context, guildID string) (*ConfessConfig, error) {
	coll, err := s.confessColl(confessConfigCollName)
	if err != nil {
		return nil, err
	}
	var cfg ConfessConfig
	if err := coll.FindOne(ctx, bson.M{"_id": guildID}).Decode(&cfg); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &cfg, nil
}

// SaveConfessConfig stores the setup fields, keeping the confession counter.
func (s *Store) SaveConfessConfig(ctx context.Context, cfg ConfessConfig) error {
	coll, err := s.confessColl(confessConfigCollName)
	if err != nil {
		return err
	}
	set := bson.M{
		"channel_id":     cfg.ChannelID,
		"log_channel_id": cfg.LogChannelID,
		"reveal_role_id": cfg.RevealRoleID,
		"reader_role_id": cfg.ReaderRoleID,
		"cooldown_min":   cfg.CooldownMin,
		"min_days":       cfg.MinDays,
		"updated_at":     time.Now().UTC(),
	}
	_, err = coll.UpdateOne(ctx, bson.M{"_id": cfg.GuildID},
		bson.M{"$set": set, "$setOnInsert": bson.M{"counter": 0}},
		options.Update().SetUpsert(true))
	return err
}

// NextConfessionNum atomically hands out the next public confession number.
func (s *Store) NextConfessionNum(ctx context.Context, guildID string) (int, error) {
	coll, err := s.confessColl(confessConfigCollName)
	if err != nil {
		return 0, err
	}
	var cfg ConfessConfig
	err = coll.FindOneAndUpdate(ctx, bson.M{"_id": guildID}, bson.M{"$inc": bson.M{"counter": 1}},
		options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&cfg)
	if err != nil {
		return 0, err
	}
	return cfg.Counter, nil
}

// InsertConfession stores a new confession or reply and sets its ID.
func (s *Store) InsertConfession(ctx context.Context, c *Confession) error {
	coll, err := s.confessColl(confessionCollName)
	if err != nil {
		return err
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	res, err := coll.InsertOne(ctx, c)
	if err != nil {
		return err
	}
	if id, ok := res.InsertedID.(primitive.ObjectID); ok {
		c.ID = id
	}
	return nil
}

// UpdateConfession sets fields on one confession or reply.
func (s *Store) UpdateConfession(ctx context.Context, id primitive.ObjectID, set bson.M) error {
	coll, err := s.confessColl(confessionCollName)
	if err != nil {
		return err
	}
	_, err = coll.UpdateByID(ctx, id, bson.M{"$set": set})
	return err
}

// ClaimHeld moves a held item to a new status exactly once, so two mods
// pressing Approve/Reject together can't both act. ok is false if it was
// already handled.
func (s *Store) ClaimHeld(ctx context.Context, id primitive.ObjectID, status string) (*Confession, bool, error) {
	coll, err := s.confessColl(confessionCollName)
	if err != nil {
		return nil, false, err
	}
	var c Confession
	err = coll.FindOneAndUpdate(ctx, bson.M{"_id": id, "status": ConfessHeld}, bson.M{"$set": bson.M{"status": status}},
		options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&c)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &c, true, nil
}

// ConfessionByID loads one confession or reply.
func (s *Store) ConfessionByID(ctx context.Context, id primitive.ObjectID) (*Confession, error) {
	return s.findConfession(ctx, bson.M{"_id": id})
}

// ConfessionByNum loads a posted (or deleted) confession by its number, or
// one of its replies when anon > 0.
func (s *Store) ConfessionByNum(ctx context.Context, guildID string, num, anon int) (*Confession, error) {
	filter := bson.M{"guild_id": guildID, "num": num, "kind": ConfessKindPost}
	if anon > 0 {
		filter = bson.M{"guild_id": guildID, "num": num, "kind": ConfessKindReply, "anon": anon}
	}
	return s.findConfession(ctx, filter)
}

func (s *Store) findConfession(ctx context.Context, filter bson.M) (*Confession, error) {
	coll, err := s.confessColl(confessionCollName)
	if err != nil {
		return nil, err
	}
	var c Confession
	if err := coll.FindOne(ctx, filter).Decode(&c); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &c, nil
}

// LastConfessionAt returns when the user last submitted a confession (any
// status), for the cooldown. Zero if never.
func (s *Store) LastConfessionAt(ctx context.Context, guildID, userID string) (time.Time, error) {
	coll, err := s.confessColl(confessionCollName)
	if err != nil {
		return time.Time{}, err
	}
	var c Confession
	err = coll.FindOne(ctx, bson.M{"guild_id": guildID, "author_id": userID, "kind": ConfessKindPost},
		options.FindOne().SetSort(bson.D{{Key: "created_at", Value: -1}})).Decode(&c)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return c.CreatedAt, nil
}

// ReplierNumber returns the user's stable "Anonymous #n" in a confession's
// thread, adding them if new. The original confessor gets 0 (shown as OP).
func (s *Store) ReplierNumber(ctx context.Context, postID primitive.ObjectID, userID string) (int, error) {
	coll, err := s.confessColl(confessionCollName)
	if err != nil {
		return 0, err
	}
	var c Confession
	err = coll.FindOneAndUpdate(ctx, bson.M{"_id": postID}, bson.M{"$addToSet": bson.M{"repliers": userID}},
		options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&c)
	if err != nil {
		return 0, err
	}
	if c.AuthorID == userID {
		return 0, nil
	}
	n := 0
	for _, id := range c.Repliers {
		if id == c.AuthorID {
			continue
		}
		n++
		if id == userID {
			return n, nil
		}
	}
	return 0, fmt.Errorf("replier not recorded")
}

// AddReporter records a report; isNew is false if this user already reported it.
func (s *Store) AddReporter(ctx context.Context, id primitive.ObjectID, userID string) (count int, isNew bool, err error) {
	coll, err := s.confessColl(confessionCollName)
	if err != nil {
		return 0, false, err
	}
	var before Confession
	err = coll.FindOneAndUpdate(ctx, bson.M{"_id": id}, bson.M{"$addToSet": bson.M{"reporters": userID}},
		options.FindOneAndUpdate().SetReturnDocument(options.Before)).Decode(&before)
	if err != nil {
		return 0, false, err
	}
	for _, r := range before.Reporters {
		if r == userID {
			return len(before.Reporters), false, nil
		}
	}
	return len(before.Reporters) + 1, true, nil
}

// SetConfessBlock blocks or unblocks a user from confessing in a guild.
func (s *Store) SetConfessBlock(ctx context.Context, guildID, userID string, blocked bool) error {
	coll, err := s.confessColl(confessBlockCollName)
	if err != nil {
		return err
	}
	key := bson.M{"_id": guildID + ":" + userID}
	if !blocked {
		_, err = coll.DeleteOne(ctx, key)
		return err
	}
	_, err = coll.UpdateOne(ctx, key, bson.M{"$set": bson.M{"guild_id": guildID, "user_id": userID, "at": time.Now().UTC()}},
		options.Update().SetUpsert(true))
	return err
}

// ConfessBlocked reports whether the user is blocked from confessing.
func (s *Store) ConfessBlocked(ctx context.Context, guildID, userID string) (bool, error) {
	coll, err := s.confessColl(confessBlockCollName)
	if err != nil {
		return false, err
	}
	n, err := coll.CountDocuments(ctx, bson.M{"_id": guildID + ":" + userID})
	return n > 0, err
}
