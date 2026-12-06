package main

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"

	"vatsapartment-go/db"
)

//go:embed blog-content/*.html
var bundledBlogContent embed.FS

var blogSlug = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

func readBundledBlogs() ([]BlogPost, error) {
	files, err := fs.Glob(bundledBlogContent, "blog-content/*.html")
	if err != nil || len(files) == 0 {
		return nil, fmt.Errorf("no bundled blog posts found")
	}
	posts := make([]BlogPost, 0, len(files))
	seen := make(map[string]bool, len(files))
	for _, name := range files {
		raw, err := bundledBlogContent.ReadFile(name)
		if err != nil {
			return nil, err
		}
		header, body, found := strings.Cut(string(raw), "\n---\n")
		metadata := make(map[string]string)
		for _, line := range strings.Split(header, "\n") {
			key, value, ok := strings.Cut(line, ":")
			if ok {
				metadata[key] = strings.TrimSpace(value)
			}
		}
		post := BlogPost{Slug: metadata["SLUG"], Title: metadata["TITLE"], Excerpt: metadata["EXCERPT"],
			ImageURL: metadata["IMAGE"], Content: strings.TrimSpace(body)}
		if !found || !blogSlug.MatchString(post.Slug) || post.Title == "" || post.Content == "" || seen[post.Slug] {
			return nil, fmt.Errorf("invalid or duplicate blog post in %s", path.Base(name))
		}
		seen[post.Slug] = true
		posts = append(posts, post)
	}
	return posts, nil
}

func publishBundledBlogs(ctx context.Context) (int, int, error) {
	posts, err := readBundledBlogs()
	if err != nil {
		return 0, 0, err
	}
	tx, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	var changed int
	for _, post := range posts {
		var slug string
		err := tx.QueryRowContext(ctx, `INSERT INTO blog_posts (id, slug, title, excerpt, image_url, content, status)
			VALUES ($1,$2,$3,$4,$5,$6,'published')
			ON CONFLICT (slug) DO UPDATE SET status='published', updated_at=NOW()
			WHERE blog_posts.status='draft' RETURNING slug`, "bundled_"+post.Slug, post.Slug, post.Title,
			post.Excerpt, post.ImageURL, post.Content).Scan(&slug)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return 0, 0, fmt.Errorf("publish %s: %w", post.Slug, err)
		}
		changed++
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return len(posts), changed, nil
}
