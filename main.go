package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	port := getenv("PORT", "8080")

	store, err := NewAWSStore(context.Background(), getenv("TABLE_NAME", "items"), getenv("BUCKET_NAME", "items-bucket"))
	if err != nil {
		log.Fatalf("AWS setup failed: %v", err)
	}
	// LocalStack may still be starting, so retry creating the table and bucket.
	const attempts = 30
	for i := 1; ; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		err := store.EnsureResources(ctx)
		cancel()
		if err == nil {
			log.Println("DynamoDB table and S3 bucket are ready")
			break
		}
		if i == attempts {
			log.Fatalf("AWS resources not ready after %d attempts: %v", attempts, err)
		}
		log.Printf("waiting for AWS (attempt %d/%d): %v", i, attempts, err)
		time.Sleep(2 * time.Second)
	}

	srv := &http.Server{
		Addr:              ":" + port, // listen on all interfaces (required inside a container)
		Handler:           NewServer(store),
		ReadHeaderTimeout: 5 * time.Second,
	}

	// Stop cleanly on Ctrl+C (SIGINT) or `docker stop` (SIGTERM).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("API listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown error: %v", err)
	}
	log.Println("stopped")
}
