package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lib/pq"
	"vatsapartment-go/db"
)

type blogSection struct {
	Heading    string   `json:"heading"`
	Paragraphs []string `json:"paragraphs"`
}

type blogInput struct {
	Title      string        `json:"title"`
	Slug       string        `json:"slug"`
	Excerpt    string        `json:"excerpt"`
	Content    string        `json:"content"`
	ImageURL   string        `json:"image_url"`
	Status     string        `json:"status"`
	RevisionOf string        `json:"revision_of"`
	Intro      string        `json:"intro"`
	Sections   []blogSection `json:"sections"`
}

var newBlogSlug = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

type publicBlog struct {
	Title       string `json:"title"`
	Slug        string `json:"slug"`
	Excerpt     string `json:"excerpt"`
	URL         string `json:"url"`
	Author      string `json:"author"`
	ImageURL    string `json:"image_url,omitempty"`
	CreatedAt   string `json:"created_at"`
	ContentHTML string `json:"content_html,omitempty"`
}

func publicBlogView(post BlogPost, createdAt string) publicBlog {
	return publicBlog{
		Title: post.Title, Slug: post.Slug, Excerpt: post.Excerpt, URL: siteURL + "/blog/" + post.Slug,
		Author: post.Author, ImageURL: post.ImageURL, CreatedAt: createdAt, ContentHTML: post.Content,
	}
}

func handleAPIBlogList(w http.ResponseWriter, _ *http.Request) {
	jsonContent(w)
	posts, err := getPublishedBlogs(0)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "Unable to load articles"})
		return
	}
	items := make([]publicBlog, 0, len(posts))
	for _, post := range posts {
		items = append(items, publicBlogView(post, post.CreatedISO))
	}
	json.NewEncoder(w).Encode(map[string][]publicBlog{"posts": items})
}

func handleAPIBlogGet(w http.ResponseWriter, r *http.Request) {
	jsonContent(w)
	post, createdAt, err := getPublishedBlog(r.Context(), r.PathValue("slug"))
	if errors.Is(err, sql.ErrNoRows) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "Article not found"})
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "Unable to load article"})
		return
	}
	json.NewEncoder(w).Encode(publicBlogView(post, createdAt))
}

func handleAPIBlogCreate(w http.ResponseWriter, r *http.Request) {
	jsonContent(w)
	reply := func(status int, result map[string]any) {
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(result)
	}
	fail := func(status int, message string) { reply(status, map[string]any{"error": message}) }
	key := r.Header.Get("X-API-Key")
	permission := ""
	if key != "" {
		err := db.DB.QueryRowContext(r.Context(), `
			UPDATE api_keys SET last_used_at = NOW()
			WHERE key = $1 AND COALESCE(permissions, 'blog') IN ('blog','blog_daily')
			RETURNING COALESCE(permissions,'blog')`, key).Scan(&permission)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("Blog API key lookup: %v", err)
			fail(http.StatusInternalServerError, "Unable to check API access")
			return
		}
	}
	if permission == "" {
		fail(http.StatusUnauthorized, "Invalid or missing API key")
		return
	}

	var body blogInput
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(http.StatusBadRequest, "Invalid JSON body")
		return
	}
	body.Title = strings.TrimSpace(body.Title)
	if body.Status == "" {
		body.Status = "draft"
	}
	if body.Title == "" || (body.Status != "draft" && body.Status != "published") {
		fail(http.StatusBadRequest, "A title and valid status are required")
		return
	}
	if body.Slug == "" {
		body.Slug = strings.ToLower(strings.ReplaceAll(body.Title, " ", "-"))
	}

	now := time.Now()
	id := fmt.Sprintf("blog_%d", now.UnixNano())
	if permission == "blog_daily" {
		if body.RevisionOf != "" || body.Status != "published" {
			fail(http.StatusForbidden, "The daily key can only publish new articles")
			return
		}
		if err := renderDailyArticle(&body); err != nil {
			fail(http.StatusBadRequest, err.Error())
			return
		}
		id = "blog_daily_" + now.In(propertyTimeZone).Format(time.DateOnly)
	}

	if strings.TrimSpace(body.Content) == "" {
		fail(http.StatusBadRequest, "Content is required")
		return
	}
	if body.RevisionOf != "" {
		if body.Status != "draft" {
			fail(http.StatusBadRequest, "A revision must be created as a draft")
			return
		}
		err := db.DB.QueryRowContext(r.Context(), `
			INSERT INTO blog_posts (id, title, slug, excerpt, content, image_url, status, revision_of, author)
			SELECT 'revision_' || id, $1, 'review-' || slug, $2, $3, COALESCE(NULLIF($4,''), image_url), 'draft', id, author
			FROM blog_posts WHERE slug = $5 AND status = 'published' AND revision_of IS NULL
			ON CONFLICT (id) DO UPDATE SET id = EXCLUDED.id
			RETURNING id, slug`, body.Title, body.Excerpt, body.Content, body.ImageURL, body.RevisionOf).Scan(&id, &body.Slug)
		if errors.Is(err, sql.ErrNoRows) {
			fail(http.StatusNotFound, "Published article not found")
			return
		}
		if err != nil {
			log.Printf("Create blog revision: %v", err)
			fail(http.StatusInternalServerError, "Unable to save revision")
			return
		}
	} else {
		_, err := db.DB.ExecContext(r.Context(), `
			INSERT INTO blog_posts (id, title, slug, excerpt, content, image_url, status)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`, id, body.Title, body.Slug, body.Excerpt, body.Content, body.ImageURL, body.Status)
		var pgErr *pq.Error
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			fail(http.StatusConflict, "This slug already exists or the daily article has already been published")
			return
		}
		if err != nil {
			log.Printf("Create blog post: %v", err)
			fail(http.StatusInternalServerError, "Unable to save article")
			return
		}
	}
	reply(http.StatusCreated, map[string]any{"success": true, "id": id, "slug": body.Slug})
}

func renderDailyArticle(body *blogInput) error {
	if !newBlogSlug.MatchString(body.Slug) || len(body.Slug) > 100 ||
		utf8.RuneCountInString(body.Title) > 85 ||
		utf8.RuneCountInString(strings.TrimSpace(body.Excerpt)) < 75 ||
		utf8.RuneCountInString(body.Excerpt) > 170 {
		return errors.New("A valid slug, title and 75–170 character excerpt are required")
	}
	if len(body.Sections) < 3 || len(body.Sections) > 7 || strings.TrimSpace(body.Intro) == "" {
		return errors.New("An introduction and 3–7 sections are required")
	}
	var content strings.Builder
	fmt.Fprintf(&content, "<p>%s</p>\n", html.EscapeString(strings.TrimSpace(body.Intro)))
	wordCount := len(strings.Fields(body.Intro))
	for _, section := range body.Sections {
		if strings.TrimSpace(section.Heading) == "" || len(section.Paragraphs) == 0 {
			return errors.New("Each section needs a heading and at least one paragraph")
		}
		fmt.Fprintf(&content, "<h2>%s</h2>\n", html.EscapeString(strings.TrimSpace(section.Heading)))
		for _, paragraph := range section.Paragraphs {
			if strings.TrimSpace(paragraph) == "" {
				return errors.New("Empty paragraphs are not allowed")
			}
			wordCount += len(strings.Fields(paragraph))
			fmt.Fprintf(&content, "<p>%s</p>\n", html.EscapeString(strings.TrimSpace(paragraph)))
		}
	}
	if wordCount < 350 || wordCount > 1000 {
		return errors.New("The article must contain 350–1000 words")
	}
	content.WriteString(`<p>See the <a href="/room-showcase">Vats Apartment room tour</a>, <a href="/location">find the property near LPU</a>, or <a href="/book-now">check current room availability</a>.</p>`)
	body.Content, body.ImageURL = content.String(), ""
	return nil
}

func saveExistingBlog(r *http.Request, post BlogPost) error {
	ctx := r.Context()
	tx, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var originalID, storedSlug string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(revision_of,''), slug
		FROM blog_posts WHERE id=$1 FOR UPDATE`, post.ID).Scan(&originalID, &storedSlug); err != nil {
		return err
	}
	if originalID != "" && post.Status == "published" {
		result, err := tx.ExecContext(ctx, `UPDATE blog_posts SET title=$1, excerpt=$2, content=$3, image_url=$4,
			updated_at=NOW() WHERE id=$5 AND status='published'`, post.Title, post.Excerpt, post.Content, post.ImageURL, originalID)
		if err != nil {
			return err
		}
		if updated, err := result.RowsAffected(); err != nil || updated != 1 {
			return errors.New("the original article is no longer published")
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM blog_posts WHERE id=$1`, post.ID); err != nil {
			return err
		}
	} else {
		if originalID != "" {
			post.Slug = storedSlug
		}
		if _, err := tx.ExecContext(ctx, `UPDATE blog_posts SET title=$1, slug=$2, excerpt=$3, content=$4,
			image_url=$5, status=$6, updated_at=NOW() WHERE id=$7`,
			post.Title, post.Slug, post.Excerpt, post.Content, post.ImageURL, post.Status, post.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
