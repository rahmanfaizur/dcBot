package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// SavedPlaylist is a named queue snapshot for a guild.
type SavedPlaylist struct {
	ID        string    `bson:"_id" json:"id"`
	GuildID   string    `bson:"guild_id" json:"guild_id"`
	Name      string    `bson:"name" json:"name"`
	Tracks    []Track   `bson:"tracks" json:"tracks"`
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
}

func playlistDocID(guildID, name string) string {
	return guildID + "::" + strings.ToLower(strings.TrimSpace(name))
}

// SavePlaylist upserts a named playlist for a guild.
func (s *Store) SavePlaylist(ctx context.Context, guildID, name string, tracks []Track) error {
	if s == nil || s.playlists == nil {
		return fmt.Errorf("store is not configured")
	}
	guildID = strings.TrimSpace(guildID)
	name = strings.TrimSpace(name)
	if guildID == "" || name == "" {
		return fmt.Errorf("guild id and name are required")
	}
	if tracks == nil {
		tracks = []Track{}
	}
	doc := SavedPlaylist{
		ID:        playlistDocID(guildID, name),
		GuildID:   guildID,
		Name:      name,
		Tracks:    tracks,
		UpdatedAt: time.Now().UTC(),
	}
	opts := options.Update().SetUpsert(true)
	_, err := s.playlists.UpdateByID(ctx, doc.ID, bson.M{"$set": doc}, opts)
	if err != nil {
		return fmt.Errorf("saving playlist: %w", err)
	}
	return nil
}

// GetPlaylist loads a named playlist.
func (s *Store) GetPlaylist(ctx context.Context, guildID, name string) (*SavedPlaylist, error) {
	if s == nil || s.playlists == nil {
		return nil, fmt.Errorf("store is not configured")
	}
	var doc SavedPlaylist
	err := s.playlists.FindOne(ctx, bson.M{"_id": playlistDocID(guildID, name)}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if doc.Tracks == nil {
		doc.Tracks = []Track{}
	}
	return &doc, nil
}

// ListPlaylists returns saved playlists for a guild.
func (s *Store) ListPlaylists(ctx context.Context, guildID string, limit int64) ([]SavedPlaylist, error) {
	if s == nil || s.playlists == nil {
		return nil, fmt.Errorf("store is not configured")
	}
	if limit <= 0 {
		limit = 25
	}
	opts := options.Find().SetSort(bson.D{{Key: "updated_at", Value: -1}}).SetLimit(limit)
	cur, err := s.playlists.Find(ctx, bson.M{"guild_id": guildID}, opts)
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []SavedPlaylist
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []SavedPlaylist{}
	}
	return out, nil
}

// DeletePlaylist removes a named playlist.
func (s *Store) DeletePlaylist(ctx context.Context, guildID, name string) (bool, error) {
	if s == nil || s.playlists == nil {
		return false, fmt.Errorf("store is not configured")
	}
	res, err := s.playlists.DeleteOne(ctx, bson.M{"_id": playlistDocID(guildID, name)})
	if err != nil {
		return false, err
	}
	return res.DeletedCount > 0, nil
}
