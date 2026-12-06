package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/lib/pq"

	"vatsapartment-go/db"
)

func handleAPIRooms(w http.ResponseWriter, r *http.Request) {
	jsonContent(w)
	rooms, err := getRooms()
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"rooms": []Room{}})
		return
	}
	if rooms == nil {
		rooms = []Room{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"rooms": rooms})
}

func handleAPIBookings(w http.ResponseWriter, r *http.Request) {
	if !requireAPIAdmin(w, r) {
		return
	}
	rows, err := db.DB.Query("SELECT id, COALESCE(room_id,''), COALESCE(status,'inactive') as status FROM tenants")
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"bookings": []interface{}{}})
		return
	}
	defer rows.Close()

	type Booking struct {
		ID     string `json:"id"`
		RoomID string `json:"roomId"`
		Status string `json:"status"`
	}
	var bookings []Booking
	for rows.Next() {
		var b Booking
		rows.Scan(&b.ID, &b.RoomID, &b.Status)
		bookings = append(bookings, b)
	}
	if bookings == nil {
		bookings = []Booking{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"bookings": bookings})
}

func handleAPIAssignments(w http.ResponseWriter, r *http.Request) {
	if !requireAPIAdmin(w, r) {
		return
	}
	rows, err := db.DB.Query("SELECT id, COALESCE(room_id,''), CASE WHEN status = 'active' AND (end_date IS NULL OR end_date = '') AND room_id IS NOT NULL THEN 1 ELSE 0 END as is_active FROM tenants")
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"assignments": []interface{}{}})
		return
	}
	defer rows.Close()

	type Assignment struct {
		ID       string `json:"id"`
		RoomID   string `json:"roomId"`
		IsActive bool   `json:"isActive"`
	}
	var assignments []Assignment
	for rows.Next() {
		var a Assignment
		var active int
		rows.Scan(&a.ID, &a.RoomID, &active)
		a.IsActive = active == 1
		assignments = append(assignments, a)
	}
	if assignments == nil {
		assignments = []Assignment{}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"assignments": assignments})
}

func requireAPIAdmin(w http.ResponseWriter, r *http.Request) bool {
	jsonContent(w)
	w.Header().Set("Cache-Control", "private, no-store")
	if sessionPrincipal(r, adminSession) == "" {
		bookingError(w, http.StatusUnauthorized, "Sign in as an administrator.")
		return false
	}
	return true
}

var propertyTimeZone = time.FixedZone("IST", 5*60*60+30*60)

type bookingRequest struct {
	Room  string `json:"room"`
	Date  string `json:"date"`
	Name  string `json:"name"`
	Phone string `json:"phone"`
}

func (body *bookingRequest) validate(now time.Time) string {
	body.Room = strings.TrimSpace(body.Room)
	body.Name = strings.TrimSpace(body.Name)
	body.Phone = strings.TrimSpace(body.Phone)
	body.Date = strings.TrimSpace(body.Date)
	body.Phone = strings.TrimPrefix(strings.NewReplacer(" ", "", "-", "").Replace(body.Phone), "+91")
	if body.Name == "" || len(body.Name) > 200 {
		return "Enter your full name."
	}
	if len(body.Phone) != 10 || strings.Trim(body.Phone, "0123456789") != "" {
		return "Enter a 10-digit Indian mobile number."
	}
	date, err := time.ParseInLocation(time.DateOnly, body.Date, propertyTimeZone)
	if err != nil || date.Format(time.DateOnly) < now.In(propertyTimeZone).Format(time.DateOnly) {
		return "Choose a move-in date of today or later."
	}
	return ""
}

func bookingError(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func handleCreateBooking(w http.ResponseWriter, r *http.Request) {
	jsonContent(w)
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var body bookingRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		bookingError(w, http.StatusBadRequest, "Unable to read your booking request.")
		return
	}
	if message := body.validate(time.Now()); message != "" {
		bookingError(w, http.StatusBadRequest, message)
		return
	}

	savedID, status, message := saveBooking(r, body)
	if message != "" {
		bookingError(w, status, message)
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "id": savedID})
}

func saveBooking(r *http.Request, body bookingRequest) (string, int, string) {
	id := fmt.Sprintf("T%d", time.Now().UnixNano())
	var savedID string
	var err error
	if body.Room == "" {
		err = db.DB.QueryRowContext(r.Context(), `
            INSERT INTO tenants (id, name, phone, check_in_date, status)
            VALUES ($1,$2,$3,$4,'pending')
            ON CONFLICT (phone) DO UPDATE SET phone=EXCLUDED.phone
            WHERE tenants.status='pending' AND tenants.room_id IS NULL
                AND tenants.check_in_date=EXCLUDED.check_in_date AND tenants.name=EXCLUDED.name
            RETURNING id`, id, body.Name, body.Phone, body.Date).Scan(&savedID)
	} else {
		err = db.DB.QueryRowContext(r.Context(), `
            INSERT INTO tenants (id, name, phone, room_id, rent_amount, check_in_date, status)
            SELECT $1,$2,$3,r.id,r.price,$4,'pending' FROM rooms r
            WHERE r.id=$5 AND r.id<>'BUILDING' AND r.price>0
              AND NOT EXISTS (SELECT 1 FROM tenants t WHERE t.room_id=r.id AND t.status='active'
                  AND (t.end_date IS NULL OR t.end_date=''))
            ON CONFLICT (phone) DO UPDATE SET phone=EXCLUDED.phone
            WHERE tenants.status='pending' AND tenants.room_id=EXCLUDED.room_id
                AND tenants.check_in_date=EXCLUDED.check_in_date AND tenants.name=EXCLUDED.name
            RETURNING id`, id, body.Name, body.Phone, body.Date, body.Room).Scan(&savedID)
	}
	if err == sql.ErrNoRows {
		message := "This room may no longer be available, or your phone number is already registered. Refresh the page or contact us on WhatsApp."
		if body.Room == "" {
			message = "This phone number already has a request or tenancy. Contact us on WhatsApp to update it."
		}
		return "", http.StatusConflict, message
	}
	if err != nil {
		if pgError, ok := err.(*pq.Error); ok {
			log.Printf("Booking request save failed (Postgres %s)", pgError.Code)
		} else {
			log.Printf("Booking request save failed: %T", err)
		}
		return "", http.StatusInternalServerError, "We could not save your request. Please try again."
	}
	return savedID, http.StatusOK, ""
}
