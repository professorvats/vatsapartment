package main

import (
	"fmt"
	"log"
	"math"
	"net/http"
	"net/smtp"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	"vatsapartment-go/db"
)

type Room struct {
	ID         string
	RoomNumber string
	Floor      int
	Type       string
	Price      float64
	Status     string
}

type FloorGroup struct {
	Label string
	Rooms []Room
}

func handleHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	offer := strings.TrimSpace(os.Getenv("SINGLE_TENANT_OFFER"))
	data := map[string]interface{}{"BookingCTA": "Check availability", "Offer": offer}
	rooms, err := getRooms()
	if err == nil {
		if len(availableBookingRooms(rooms)) == 0 {
			data["BookingCTA"] = "Join the waitlist"
		}
		var lowest Room
		for _, room := range rooms {
			if room.Price > 0 && (lowest.Price == 0 || room.Price < lowest.Price) {
				lowest = room
			}
		}
		data["StartingRent"] = lowest.Price
		if isDoubleRoom(lowest.Type) {
			data["SharedRent"] = lowest.Price / 2
		}
	}
	render(w, "home.html", data)
}

func handleLogout(w http.ResponseWriter, r *http.Request) {
	if endSession(w, r, adminSession) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

func handleBookNow(w http.ResponseWriter, r *http.Request) {
	renderBookingPage(w, bookingRequest{}, "", false)
}

func handleBookingForm(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Unable to read your booking request.", http.StatusBadRequest)
		return
	}
	body := bookingRequest{Room: r.PostForm.Get("room"), Name: r.PostForm.Get("name"),
		Phone: r.PostForm.Get("phone"), Date: r.PostForm.Get("date")}
	if message := body.validate(time.Now()); message != "" {
		renderBookingPage(w, body, message, false)
		return
	}
	_, _, message := saveBooking(r, body)
	renderBookingPage(w, body, message, message == "")
}

func renderBookingPage(w http.ResponseWriter, request bookingRequest, message string, saved bool) {
	rooms, err := getRooms()
	if err != nil {
		http.Error(w, "Failed to load rooms", 500)
		return
	}
	grouped := groupByFloor(rooms)

	availableRooms := availableBookingRooms(rooms)

	render(w, "booknow.html", map[string]interface{}{
		"Floors":           grouped,
		"Rooms":            rooms,
		"AvailableRooms":   availableRooms,
		"NoRoomsAvailable": len(availableRooms) == 0,
		"Request":          request,
		"Error":            message,
		"Saved":            saved,
		"Offer":            strings.TrimSpace(os.Getenv("SINGLE_TENANT_OFFER")),
		"Today":            time.Now().In(propertyTimeZone).Format(time.DateOnly),
	})
}

func isDoubleRoom(roomType string) bool {
	return strings.Contains(strings.ToLower(roomType), "double")
}

func formatRent(amount float64) string {
	precision := 0
	if math.Trunc(amount) != amount {
		precision = 2
	}
	number := fmt.Sprintf("%.*f", precision, amount)
	whole, fraction, hasFraction := strings.Cut(number, ".")
	for i := len(whole) - 3; i > 0; i -= 2 {
		whole = whole[:i] + "," + whole[i:]
	}
	if hasFraction {
		return whole + "." + fraction
	}
	return whole
}

func availableBookingRooms(rooms []Room) []Room {
	var available []Room
	for _, room := range rooms {
		if room.Status == "vacant" && room.Price > 0 {
			available = append(available, room)
		}
	}
	return available
}

func handleRoomShowcase(w http.ResponseWriter, r *http.Request) {
	render(w, "showcase.html", nil)
}

func handleLocation(w http.ResponseWriter, r *http.Request) {
	render(w, "location.html", nil)
}

func handleContact(w http.ResponseWriter, r *http.Request) {
	render(w, "contact.html", nil)
}

func handleLogin(w http.ResponseWriter, r *http.Request) {
	render(w, "login.html", nil)
}

func handlePrivacy(w http.ResponseWriter, r *http.Request) {
	render(w, "privacy.html", nil)
}

func handleTerms(w http.ResponseWriter, r *http.Request) {
	render(w, "terms.html", nil)
}

func handleSupport(w http.ResponseWriter, r *http.Request) {
	render(w, "support.html", nil)
}

func handleLoginPost(w http.ResponseWriter, r *http.Request) {
	username := r.FormValue("username")
	password := r.FormValue("password")

	adminLogin := func() string {
		if db.IsLegacyAdminPassword(password) {
			return ""
		}
		var id, hash string
		err := db.DB.QueryRowContext(r.Context(), "SELECT id, password_hash FROM users WHERE username=$1 AND role='admin'", username).Scan(&id, &hash)
		if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
			return ""
		}
		return id
	}
	tenantLogin := func() string {
		var id, hash string
		err := db.DB.QueryRowContext(r.Context(), "SELECT id, COALESCE(password_hash,'') FROM tenants WHERE phone=$1 AND status='active'", username).Scan(&id, &hash)
		if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
			return ""
		}
		return id
	}

	kind, dashboard, check := adminSession, "/admin/dashboard", adminLogin
	fallbackKind, fallbackDashboard, fallbackCheck := tenantSession, "/tenant/dashboard", tenantLogin
	if len(username) >= 10 && strings.Trim(username, "+0123456789") == "" {
		kind, fallbackKind = fallbackKind, kind
		dashboard, fallbackDashboard = fallbackDashboard, dashboard
		check, fallbackCheck = fallbackCheck, check
	}
	principal := check()
	if principal == "" {
		principal, kind, dashboard = fallbackCheck(), fallbackKind, fallbackDashboard
	}
	if principal != "" {
		if err := startSession(w, r, kind, principal); err != nil {
			log.Printf("Login session creation failed: %v", err)
			http.Error(w, "Sign-in is temporarily unavailable.", http.StatusServiceUnavailable)
			return
		}
		http.Redirect(w, r, dashboard, http.StatusSeeOther)
		return
	}

	render(w, "login.html", map[string]interface{}{"Error": "Invalid credentials. Please try again."})
}

func getRooms() ([]Room, error) {
	rows, err := db.DB.Query(`SELECT r.id, r.room_number, r.floor, r.type, r.price,
		CASE WHEN EXISTS (
			SELECT 1 FROM tenants t2 WHERE t2.room_id = r.id AND t2.status = 'active' AND (t2.end_date IS NULL OR t2.end_date = '')
		) THEN 'occupied' ELSE 'vacant' END as status
		FROM rooms r WHERE r.id != 'BUILDING'
		ORDER BY r.floor, r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var rooms []Room
	for rows.Next() {
		var r Room
		if err := rows.Scan(&r.ID, &r.RoomNumber, &r.Floor, &r.Type, &r.Price, &r.Status); err != nil {
			return nil, err
		}
		rooms = append(rooms, r)
	}
	return rooms, rows.Err()
}

func groupByFloor(rooms []Room) []FloorGroup {
	floorMap := make(map[int][]Room)
	for _, r := range rooms {
		floorMap[r.Floor] = append(floorMap[r.Floor], r)
	}

	labels := map[int]string{1: "GROUND FLOOR", 2: "FIRST FLOOR", 3: "SECOND FLOOR", 4: "ROOFTOP"}
	order := []int{3, 2, 1, 4}
	var groups []FloorGroup
	for _, f := range order {
		if rooms, ok := floorMap[f]; ok {
			groups = append(groups, FloorGroup{Label: labels[f], Rooms: rooms})
		}
	}
	return groups
}

func handleContactPost(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	name := r.FormValue("name")
	email := r.FormValue("email")
	message := r.FormValue("message")

	log.Printf("Contact form: name=%s email=%s", name, email)

	smtpHost := getEnv("SMTP_HOST", "smtp.gmail.com")
	smtpPort := getEnv("SMTP_PORT", "587")
	smtpUser := getEnv("SMTP_USER", "hament.mailbox@gmail.com")
	smtpPass := getEnv("SMTP_PASSWORD", "")

	body := fmt.Sprintf("From: %s <%s>\r\nSubject: Contact Form - Vats Apartment\r\n\r\nName: %s\r\nEmail: %s\r\n\r\nMessage:\r\n%s",
		name, email, name, email, message)

	if smtpPass != "" {
		auth := smtp.PlainAuth("", smtpUser, smtpPass, strings.Split(smtpHost, ":")[0])
		to := []string{smtpUser}
		msg := []byte("To: " + smtpUser + "\r\n" + body)
		addr := fmt.Sprintf("%s:%s", smtpHost, smtpPort)
		if err := smtp.SendMail(addr, auth, smtpUser, to, msg); err != nil {
			log.Printf("SMTP send error: %v", err)
		} else {
			log.Printf("Contact email sent to %s", smtpUser)
		}
	} else {
		log.Printf("SMTP not configured, contact message logged only")
	}

	render(w, "contact.html", map[string]interface{}{"Success": "Message sent successfully! We'll get back to you soon."})
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
