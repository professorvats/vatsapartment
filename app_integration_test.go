package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vatsapartment-go/db"
)

func TestBookingRequestValidation(t *testing.T) {
	now := time.Date(2026, 12, 6, 19, 5, 0, 0, time.UTC)
	body := bookingRequest{Name: " Test Student ", Phone: "+91 90000-00001", Date: "2026-12-07"}
	if err := body.validate(now); err != "" || body.Phone != "9000000001" || body.Name != "Test Student" {
		t.Fatalf("valid request: %#v, %q", body, err)
	}
	body.Date = "2026-12-06"
	if body.validate(now) == "" {
		t.Fatal("accepted a date in the past in India")
	}
}

func TestDatabaseIntegration(t *testing.T) {
	dsn := os.Getenv("VATS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("VATS_TEST_DATABASE_URL is required for PostgreSQL integration checks")
	}

	conn, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	schema := fmt.Sprintf("vats_test_%d", time.Now().UnixNano())
	if _, err := conn.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	defer conn.Exec("DROP SCHEMA " + schema + " CASCADE")
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	t.Setenv("DATABASE_URL", dsn+separator+"search_path="+schema)
	if err := db.Init(); err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()

	t.Run("booking and waitlist", testBookingFlow)
	if _, err := db.DB.Exec("ALTER TABLE tenants ALTER COLUMN check_in_date TYPE TIMESTAMP USING check_in_date::timestamp"); err != nil {
		t.Fatal(err)
	}
	t.Run("timestamp booking dates", func(t *testing.T) {
		date := time.Now().In(propertyTimeZone).AddDate(0, 0, 2).Format(time.DateOnly)
		body := bookingRequest{Room: "201", Date: date, Name: "Timestamp Test", Phone: "9000000040"}
		r := httptest.NewRequest(http.MethodPost, "/api/bookings", nil)
		first, _, message := saveBooking(r, body)
		retry, _, retryMessage := saveBooking(r, body)
		if first == "" || first != retry || message != "" || retryMessage != "" {
			t.Fatalf("could not save or retry against timestamp columns: %q %q", message, retryMessage)
		}
	})
	t.Run("portal sessions and private proofs", testPrivateProofs)
	t.Run("blog batch", testBlogBatch)
}

func testBookingFlow(t *testing.T) {
	if err := db.SeedRooms(); err != nil {
		t.Fatal(err)
	}
	date := time.Now().In(propertyTimeZone).AddDate(0, 0, 1).Format(time.DateOnly)
	request := func(room, phone string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		body := fmt.Sprintf(`{"room":%q,"name":"Test Tenant","phone":%q,"price":1,"date":%q}`, room, phone, date)
		handleCreateBooking(w, httptest.NewRequest(http.MethodPost, "/api/bookings", strings.NewReader(body)))
		return w
	}
	first := request("101", "9000000001")
	second := request("101", "9000000002")
	waitlist := request("", "9000000003")
	retry := request("101", "9000000001")
	for _, response := range []*httptest.ResponseRecorder{first, second, waitlist, retry} {
		if response.Code != http.StatusOK {
			t.Fatalf("save booking got %d: %s", response.Code, response.Body)
		}
	}
	if first.Body.String() != retry.Body.String() {
		t.Fatal("retry created a different inquiry")
	}
	if got := request("NO-SUCH-ROOM", "9000000004"); got.Code != http.StatusConflict {
		t.Fatalf("unknown room response = %d", got.Code)
	}
	var rent float64
	var moveDate string
	if err := db.DB.QueryRow("SELECT rent_amount, check_in_date FROM tenants WHERE phone='9000000001'").Scan(&rent, &moveDate); err != nil || rent != 9000 || moveDate != date {
		t.Fatalf("saved quote = %v, move-in = %q, error = %v", rent, moveDate, err)
	}

	id := func(response *httptest.ResponseRecorder) string {
		var result struct{ ID string }
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.ID == "" {
			t.Fatalf("could not read inquiry ID: %v", err)
		}
		return result.ID
	}
	r := httptest.NewRequest(http.MethodPost, "/admin/inquiries/action", nil)
	ids := []string{id(first), id(second)}
	results := make(chan string, len(ids))
	var approvals sync.WaitGroup
	for _, inquiryID := range ids {
		approvals.Go(func() { results <- approveBooking(r, inquiryID, "") })
	}
	approvals.Wait()
	close(results)
	approved := 0
	for message := range results {
		if message == "" {
			approved++
		} else if message != "The room is already occupied." {
			t.Fatalf("unexpected approval result %q", message)
		}
	}
	if approved != 1 {
		t.Fatalf("approved %d requests for the same room", approved)
	}
	if response := request("101", "9000000004"); response.Code != http.StatusConflict {
		t.Fatalf("occupied room response = %d", response.Code)
	}
	if got := approveBooking(r, id(waitlist), ""); got == "" {
		t.Fatal("approved a waitlist request without a room")
	}
	if got := approveBooking(r, id(waitlist), "102"); got != "" {
		t.Fatalf("waitlist with a room: %s", got)
	}
}

func testPrivateProofs(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("uploads", 0700); err != nil {
		t.Fatal(err)
	}
	const filename = "test-proof.png"
	if err := os.WriteFile(filepath.Join("uploads", filename), []byte("\x89PNG\r\n\x1a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const proof = "/uploads/" + filename
	if _, err := db.DB.Exec(`INSERT INTO tenants (id,name,phone,status)
		VALUES ('owner','Test Owner','9000000091','active'), ('other','Test Other','9000000092','active')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec("INSERT INTO payment_proofs (id,tenant_id,billing_month,file_path) VALUES ('test','owner','2026-12',$1)", proof); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADMIN_USERNAME", "test-admin")
	t.Setenv("ADMIN_PASSWORD", "Unique test admin password")
	if err := db.SeedAdmin(); err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRequest(http.MethodPost, "https://example.test/login", strings.NewReader("username=test-admin&password=Unique+test+admin+password"))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	adminLogin := httptest.NewRecorder()
	handleLoginPost(adminLogin, login)
	if adminLogin.Code != http.StatusSeeOther || len(adminLogin.Result().Cookies()) != 1 {
		t.Fatalf("admin login status %d", adminLogin.Code)
	}
	admin := adminLogin.Result().Cookies()[0]
	issue := func(principal string) *http.Cookie {
		t.Helper()
		w := httptest.NewRecorder()
		if err := startSession(w, login, tenantSession, principal); err != nil {
			t.Fatal(err)
		}
		cookie := w.Result().Cookies()[0]
		if !cookie.Secure || !cookie.HttpOnly || cookie.Value == principal {
			t.Fatalf("session flags or token invalid: %#v", cookie)
		}
		return cookie
	}
	owner := issue("owner")
	other := issue("other")
	read := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "https://example.test"+proof, nil)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		handleTenantUploadedFile(w, r)
		return w
	}
	if read(nil).Code != http.StatusNotFound || read(other).Code != http.StatusNotFound ||
		read(&http.Cookie{Name: tenantSession, Value: "tenant:owner"}).Code != http.StatusNotFound ||
		read(&http.Cookie{Name: adminSession, Value: "test-admin"}).Code != http.StatusNotFound {
		t.Fatal("private proof served to an unauthenticated or unrelated user")
	}
	if got := read(owner); got.Code != http.StatusOK || got.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("owner could not read their proof privately: %d", got.Code)
	}
	if read(admin).Code != http.StatusOK {
		t.Fatal("admin could not review payment proof")
	}
	logout := httptest.NewRequest(http.MethodPost, "https://example.test/tenant/logout", nil)
	logout.AddCookie(owner)
	handleTenantLogout(httptest.NewRecorder(), logout)
	if read(owner).Code != http.StatusNotFound {
		t.Fatal("revoked session still worked")
	}
}

func testBlogBatch(t *testing.T) {
	total, published, err := publishBundledBlogs(context.Background())
	if err != nil || total != 28 || published != total {
		t.Fatalf("first release: total=%d published=%d err=%v", total, published, err)
	}
	_, published, err = publishBundledBlogs(context.Background())
	if err != nil || published != 0 {
		t.Fatalf("release retry: published=%d err=%v", published, err)
	}
	posts, err := getPublishedBlogs(0)
	if err != nil || len(posts) != total {
		t.Fatalf("public index: posts=%d err=%v", len(posts), err)
	}
	tmpl, err = loadTemplates()
	if err != nil {
		t.Fatal(err)
	}
	index := httptest.NewRecorder()
	handleBlog(index, httptest.NewRequest(http.MethodGet, "/blog", nil))
	if index.Code != http.StatusOK {
		t.Fatalf("blog index: %d", index.Code)
	}
	sitemap := httptest.NewRecorder()
	handleSitemap(sitemap, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	for _, post := range posts {
		url := "/blog/" + post.Slug
		if !strings.Contains(index.Body.String(), url) || !strings.Contains(sitemap.Body.String(), url) {
			t.Errorf("post missing from public index or sitemap: %s", post.Slug)
		}
		page := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, url, nil)
		r.SetPathValue("slug", post.Slug)
		handleBlogPostPath(page, r)
		if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "blog-content") || strings.Contains(page.Body.String(), "Render error") {
			t.Errorf("post %s did not render (HTTP %d)", post.Slug, page.Code)
		}
	}

}
