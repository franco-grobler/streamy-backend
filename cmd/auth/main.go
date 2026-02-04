package main

import (
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"os"

	_ "github.com/lib/pq"

	"github.com/Franco-from-Owlish/streamy-backend/internal/auth/hashers"
	"github.com/Franco-from-Owlish/streamy-backend/internal/auth/services"
	"github.com/Franco-from-Owlish/streamy-backend/pkg/config"
)

func main() {
	// Load configuration
	cfg := config.New("auth")

	// Connect to the database
	dbHost := os.Getenv("STREAMY_AUTH_DB_HOST")
	dbPort := os.Getenv("STREAMY_AUTH_DB_PORT")
	dbUser := os.Getenv("STREAMY_AUTH_DB_USER")
	dbPassword := os.Getenv("STREAMY_AUTH_DB_PASSWORD")
	dbName := os.Getenv("STREAMY_AUTH_DB_NAME")

	dsn := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		dbHost, dbPort, dbUser, dbPassword, dbName)

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		log.Fatalf("failed to connect to database: %v", err)
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		log.Fatalf("failed to ping database: %v", err)
	}

	// Create a new Argon2ID hasher
	hasher := hashers.NewArgon2ID(64*1024, 3, 2, 16, 32)

	// Create a new UserService
	userService := services.NewUserService(db, hasher)

	// Create a new HTTP server
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("Auth service is running"))
	})

	// Start the HTTP server
	port := cfg.GetString("port")
	if port == "" {
		port = "8080"
	}

	log.Printf("Auth service listening on port %s", port)
	if err := http.ListenAndServe(":"+port, nil); err != nil {
		log.Fatalf("failed to start server: %v", err)
	}

	// Example of how to use the UserService
	user, err := userService.CreateUser("test", "password")
	if err != nil {
		log.Printf("failed to create user: %v", err)
	}

	if user != nil {
		log.Printf("user created: %v", user)
	}
}
