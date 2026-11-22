package anilist

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

const defaultEndpoint = "https://graphql.anilist.co"

// TokenSource returns the current AniList access token, or an empty string
// when the user is signed out.
type TokenSource func() (string, error)

type Client struct {
	endpoint string
	http     *http.Client
	token    TokenSource
}

var ErrNotSignedIn = errors.New("not signed in to AniList")

// Authenticated operations from a pinned client use the same credential.
type Authenticated interface {
	Viewer(context.Context) (Viewer, error)
	ListEntry(context.Context, int) (ListEntry, bool, error)
	SaveProgress(context.Context, int, int, string) (ListEntry, error)
	List(context.Context, int, string) ([]ListItem, error)
	SetStatus(context.Context, int, string) error
}

type Media struct {
	ID            int
	IDMal         int
	Title         string
	English       string
	Romaji        string
	Native        string
	Synonyms      []string
	Format        string
	Episodes      int // Total planned episodes; zero means unknown.
	AiredEpisodes int // -1 means unknown; zero means confirmed no aired episodes.
	CoverURL      string
}

func NewClient(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{endpoint: defaultEndpoint, http: httpClient}
}

func NewClientWithEndpoint(httpClient *http.Client, endpoint string) *Client {
	c := NewClient(httpClient)
	c.endpoint = endpoint
	return c
}

func NewAuthenticatedClient(httpClient *http.Client, token TokenSource) *Client {
	c := NewClient(httpClient)
	c.token = token
	return c
}

func NewAuthenticatedClientWithEndpoint(httpClient *http.Client, endpoint string, token TokenSource) *Client {
	c := NewClientWithEndpoint(httpClient, endpoint)
	c.token = token
	return c
}

// accessToken reports the current token, requiring the user to be signed in.
func (c *Client) accessToken() (string, error) {
	if c.token == nil {
		return "", fmt.Errorf("AniList authentication is not configured")
	}
	token, err := c.token()
	if err != nil {
		return "", err
	}
	if token == "" {
		return "", ErrNotSignedIn
	}
	return token, nil
}

// Pin snapshots the credential and returns its fingerprint for local queue ownership.
func (c *Client) Pin() (Authenticated, string, error) {
	token, err := c.accessToken()
	if err != nil {
		return nil, "", err
	}
	pinned := *c
	pinned.token = func() (string, error) { return token, nil }
	digest := sha256.Sum256([]byte(token))
	return &pinned, hex.EncodeToString(digest[:]), nil
}

type ListEntry struct {
	ID       int
	Status   string
	Progress int
}

type ListItem struct {
	Media    Media
	Status   string
	Progress int
}

type Viewer struct {
	ID   int
	Name string
}

const mediaFields = `_id: id idMal title { romaji english native } synonyms format episodes status nextAiringEpisode { episode } coverImage { large }`

func (c *Client) Search(ctx context.Context, query string) ([]Media, error) {
	const gql = `query ($search: String!) { Page(page: 1, perPage: 20) { media(search: $search, type: ANIME, isAdult: false, sort: SEARCH_MATCH) { ` + mediaFields + ` } } }`
	var response struct {
		Page struct {
			Media []mediaResponse `json:"media"`
		} `json:"Page"`
	}
	if err := c.do(ctx, gql, map[string]any{"search": query}, &response); err != nil {
		return nil, fmt.Errorf("search AniList: %w", err)
	}
	media := make([]Media, 0, len(response.Page.Media))
	for _, item := range response.Page.Media {
		media = append(media, item.toMedia(0))
	}
	return media, nil
}

func (c *Client) Get(ctx context.Context, id int) (Media, error) {
	const gql = `query ($id: Int!) { Media(id: $id, type: ANIME) { ` + mediaFields + ` } Page(page: 1, perPage: 1) { airingSchedules(mediaId: $id, notYetAired: false, sort: EPISODE_DESC) { episode } } }`
	var response struct {
		Media *mediaResponse `json:"Media"`
		Page  struct {
			AiringSchedules []struct {
				Episode int `json:"episode"`
			} `json:"airingSchedules"`
		} `json:"Page"`
	}
	if err := c.do(ctx, gql, map[string]any{"id": id}, &response); err != nil {
		return Media{}, fmt.Errorf("get AniList media %d: %w", id, err)
	}
	if response.Media == nil {
		return Media{}, fmt.Errorf("get AniList media %d: not found", id)
	}
	latestAiredEpisode := 0
	for _, schedule := range response.Page.AiringSchedules {
		if schedule.Episode > latestAiredEpisode {
			latestAiredEpisode = schedule.Episode
		}
	}
	return response.Media.toMedia(latestAiredEpisode), nil
}

func (c *Client) Viewer(ctx context.Context) (Viewer, error) {
	const gql = `query { Viewer { id name } }`
	var response struct {
		Viewer Viewer `json:"Viewer"`
	}
	if err := c.do(ctx, gql, nil, &response); err != nil {
		return Viewer{}, fmt.Errorf("get AniList viewer: %w", err)
	}
	if response.Viewer.ID <= 0 {
		return Viewer{}, fmt.Errorf("get AniList viewer: no account returned")
	}
	return response.Viewer, nil
}

func (c *Client) ListEntry(ctx context.Context, mediaID int) (ListEntry, bool, error) {
	const gql = `query ($id: Int!) { Media(id: $id, type: ANIME) { mediaListEntry { id status progress } } }`
	var response struct {
		Media struct {
			Entry *ListEntry `json:"mediaListEntry"`
		} `json:"Media"`
	}
	if err := c.do(ctx, gql, map[string]any{"id": mediaID}, &response); err != nil {
		return ListEntry{}, false, fmt.Errorf("get AniList progress for media %d: %w", mediaID, err)
	}
	if response.Media.Entry == nil {
		return ListEntry{}, false, nil
	}
	return *response.Media.Entry, true, nil
}

func (c *Client) SaveProgress(ctx context.Context, mediaID, progress int, status string) (ListEntry, error) {
	const gql = `mutation ($mediaId: Int!, $progress: Int!, $status: MediaListStatus) { SaveMediaListEntry(mediaId: $mediaId, progress: $progress, status: $status) { id status progress } }`
	variables := map[string]any{"mediaId": mediaID, "progress": progress, "status": status}
	var response struct {
		Entry *struct {
			ID       int
			Status   string
			Progress *int
		} `json:"SaveMediaListEntry"`
	}
	if err := c.do(ctx, gql, variables, &response); err != nil {
		return ListEntry{}, fmt.Errorf("save AniList progress for media %d: %w", mediaID, err)
	}
	entry := response.Entry
	if entry == nil || entry.ID <= 0 || entry.Progress == nil || *entry.Progress < 0 ||
		*entry.Progress != progress || entry.Status == "" || (status != "" && entry.Status != status) {
		return ListEntry{}, fmt.Errorf("save AniList progress for media %d: mutation did not confirm requested progress and status", mediaID)
	}
	return ListEntry{ID: entry.ID, Status: entry.Status, Progress: *entry.Progress}, nil
}

func (c *Client) List(ctx context.Context, userID int, status string) ([]ListItem, error) {
	gql := `query ($userId: Int!, $status: MediaListStatus!) { MediaListCollection(userId: $userId, type: ANIME, status: $status) { lists { entries { status progress media { ` + mediaFields + ` } } } } }`
	variables := map[string]any{"userId": userID, "status": status}
	if status == "" {
		gql = `query ($userId: Int!) { MediaListCollection(userId: $userId, type: ANIME) { lists { entries { status progress media { ` + mediaFields + ` } } } } }`
		variables = map[string]any{"userId": userID}
	}
	var response struct {
		Collection struct {
			Lists []struct {
				Entries []struct {
					Status   string        `json:"status"`
					Progress int           `json:"progress"`
					Media    mediaResponse `json:"media"`
				} `json:"entries"`
			} `json:"lists"`
		} `json:"MediaListCollection"`
	}
	if err := c.do(ctx, gql, variables, &response); err != nil {
		return nil, fmt.Errorf("list AniList media with status %s: %w", status, err)
	}
	var items []ListItem
	for _, list := range response.Collection.Lists {
		for _, entry := range list.Entries {
			items = append(items, ListItem{Media: entry.Media.toMedia(0), Status: entry.Status, Progress: entry.Progress})
		}
	}
	return items, nil
}

func (c *Client) SetStatus(ctx context.Context, mediaID int, status string) error {
	const gql = `mutation ($mediaId: Int!, $status: MediaListStatus!) { SaveMediaListEntry(mediaId: $mediaId, status: $status) { id } }`
	if err := c.do(ctx, gql, map[string]any{"mediaId": mediaID, "status": status}, &struct {
		Entry struct {
			ID int `json:"id"`
		} `json:"SaveMediaListEntry"`
	}{}); err != nil {
		return fmt.Errorf("set AniList status for media %d: %w", mediaID, err)
	}
	return nil
}

type mediaResponse struct {
	ID    int `json:"_id"`
	IDMal int `json:"idMal"`
	Title struct {
		Romaji  string `json:"romaji"`
		English string `json:"english"`
		Native  string `json:"native"`
	} `json:"title"`
	Synonyms          []string `json:"synonyms"`
	Format            string   `json:"format"`
	Episodes          int      `json:"episodes"`
	Status            string   `json:"status"`
	NextAiringEpisode struct {
		Episode int `json:"episode"`
	} `json:"nextAiringEpisode"`
	Cover struct {
		Large string `json:"large"`
	} `json:"coverImage"`
}

func (m mediaResponse) toMedia(latestAiredEpisode int) Media {
	title := m.Title.English
	if title == "" {
		title = m.Title.Romaji
	}
	if title == "" {
		title = m.Title.Native
	}
	airedEpisodes := -1
	switch {
	case m.Status == "NOT_YET_RELEASED":
		airedEpisodes = 0
	case m.Status == "FINISHED" && m.Episodes > 0:
		airedEpisodes = m.Episodes
	default:
		if latestAiredEpisode > 0 {
			airedEpisodes = latestAiredEpisode
		}
		// Past schedules take precedence over the estimate from the next episode.
		if airedEpisodes < 0 && m.Status != "FINISHED" && m.NextAiringEpisode.Episode > 0 {
			airedEpisodes = m.NextAiringEpisode.Episode - 1
		}
	}
	if m.Episodes > 0 && airedEpisodes > m.Episodes {
		airedEpisodes = m.Episodes
	}
	return Media{
		ID: m.ID, IDMal: m.IDMal, Title: title, English: m.Title.English, Romaji: m.Title.Romaji,
		Native: m.Title.Native, Synonyms: m.Synonyms, Format: m.Format,
		Episodes: m.Episodes, AiredEpisodes: airedEpisodes, CoverURL: m.Cover.Large,
	}
}

func (c *Client) do(ctx context.Context, query string, variables map[string]any, target any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return fmt.Errorf("encode GraphQL request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create GraphQL request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.token != nil {
		token, err := c.accessToken()
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("send GraphQL request: %w", err)
	}
	defer resp.Body.Close()
	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&envelope)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if decodeErr == nil && len(envelope.Errors) > 0 {
			return fmt.Errorf("GraphQL HTTP status %s: %s", resp.Status, envelope.Errors[0].Message)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := resp.Header.Get("Retry-After")
			if retryAfter != "" {
				return fmt.Errorf("GraphQL HTTP status %s; retry after %s", resp.Status, retryAfter)
			}
		}
		return fmt.Errorf("GraphQL HTTP status %s", resp.Status)
	}
	if decodeErr != nil {
		return fmt.Errorf("decode GraphQL response: %w", decodeErr)
	}
	if len(envelope.Errors) > 0 {
		return fmt.Errorf("GraphQL: %s", envelope.Errors[0].Message)
	}
	if err := json.Unmarshal(envelope.Data, target); err != nil {
		return fmt.Errorf("decode GraphQL data: %w", err)
	}
	return nil
}
