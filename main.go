package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	_ "github.com/lib/pq"
)

type Booking struct {
	ID      int       `json:"id"`
	UserID  int       `json:"user_id"`
	PlaceID int       `json:"place_id"`
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
}

var ErrConflict = errors.New("conflict")
var db *sql.DB

func connectDB() {
	host := getenv("DB_HOST", "localhost")
	port := getenv("DB_PORT", "5432")
	user := getenv("DB_USER", "postgres")
	pass := getenv("DB_PASSWORD", "postgres")
	name := getenv("DB_NAME", "contest")

	dsn := fmt.Sprintf(
		"postgres://%s:%s@%s:%s/%s?sslmode=disable",
		user, pass, host, port, name,
	)

	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Fatal(err)
	}

	if err = db.Ping(); err != nil {
		log.Fatal(err)
	}

	runMigrations(db)
}

func runMigrations(db *sql.DB) {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS bookings (
		   id SERIAL PRIMARY KEY,
		   user_id INTEGER NOT NULL,
		   place_id INTEGER NOT NULL,
		   time_from TIMESTAMP NOT NULL,
		   time_to TIMESTAMP NOT NULL
		 );`,
		`CREATE EXTENSION IF NOT EXISTS btree_gist;`,
		`CREATE INDEX IF NOT EXISTS bookings_place_time_idx
		 ON bookings USING GIST (
		   place_id,
		   tsrange(time_from, time_to)
		 );`,
	}

	for _, q := range queries {
		_, err := db.Exec(q)
		if err != nil {
			log.Fatal("migration error:", err)
		}
	}
}

func hasConflict(ctx context.Context, tx *sql.Tx, placeID int, from, to time.Time) (bool, error) {
	query := `
	SELECT EXISTS(
		SELECT 1 FROM bookings
		WHERE place_id = $1
		AND tsrange(time_from, time_to) && tsrange($2, $3)
	)`
	var exists bool
	err := tx.QueryRowContext(ctx, query, placeID, from, to).Scan(&exists)
	return exists, err
}

func insertBooking(ctx context.Context, tx *sql.Tx, b Booking) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO bookings(user_id, place_id, time_from, time_to)
		 VALUES ($1,$2,$3,$4)`,
		b.UserID, b.PlaceID, b.From, b.To)
	return err
}

func getBookingsByUser(ctx context.Context, userID int) ([]Booking, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id,user_id,place_id,time_from,time_to
		FROM bookings
		WHERE user_id=$1
		ORDER BY time_from, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanBookings(rows)
}

func getBookingsByPlace(ctx context.Context, placeID int) ([]Booking, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id,user_id,place_id,time_from,time_to
		FROM bookings
		WHERE place_id=$1
		ORDER BY time_from, id`, placeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanBookings(rows)
}

func scanBookings(rows *sql.Rows) ([]Booking, error) {
	var res = make([]Booking, 0)
	for rows.Next() {
		var b Booking
		err := rows.Scan(&b.ID, &b.UserID, &b.PlaceID, &b.From, &b.To)
		if err != nil {
			return nil, err
		}
		res = append(res, b)
	}
	return res, nil
}

func createBooking(ctx context.Context, b Booking) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	conflict, err := hasConflict(ctx, tx, b.PlaceID, b.From, b.To)
	if err != nil {
		return err
	}
	if conflict {
		return ErrConflict
	}

	if err = insertBooking(ctx, tx, b); err != nil {
		return err
	}

	return tx.Commit()
}

func pingHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func bookHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()

	placeID, err := strconv.Atoi(q.Get("place_id"))
	if err != nil {
		http.Error(w, "bad place_id", http.StatusBadRequest)
	}
	userID, err := strconv.Atoi(q.Get("user_id"))
	if err != nil {
		http.Error(w, "bad user_id", http.StatusBadRequest)
	}

	from, err := time.Parse(time.RFC3339, q.Get("from"))
	if err != nil {
		http.Error(w, "bad from", http.StatusBadRequest)
		return
	}
	to, err := time.Parse(time.RFC3339, q.Get("to"))
	if err != nil {
		http.Error(w, "bad to", http.StatusBadRequest)
		return
	}

	if !from.Before(to) {
		http.Error(w, "from >= to", http.StatusBadRequest)
		return
	}

	err = createBooking(r.Context(), Booking{
		UserID:  userID,
		PlaceID: placeID,
		From:    from,
		To:      to,
	})

	if err != nil {
		if errors.Is(err, ErrConflict) {
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

func bookListHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	ctx := r.Context()

	var err error
	var bookings []Booking
	if uid := q.Get("user_id"); uid != "" {
		id, _ := strconv.Atoi(uid)
		bookings, err = getBookingsByUser(ctx, id)
	} else if pid := q.Get("place_id"); pid != "" {
		id, _ := strconv.Atoi(pid)
		bookings, err = getBookingsByPlace(ctx, id)
	} else {
		http.Error(w, "need user_id or place_id", http.StatusBadRequest)
		return
	}

	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"bookings": bookings,
	})
}

func getenv(key, def string) string {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	return v
}

func main() {
	port := flag.Int("port", 8080, "port")
	flag.Parse()

	connectDB()

	http.HandleFunc("/ping", pingHandler)
	http.HandleFunc("/book", bookHandler)
	http.HandleFunc("/booklist", bookListHandler)

	addr := fmt.Sprintf(":%d", *port)
	log.Println("Server started on", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}
