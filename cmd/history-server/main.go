package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/go-while/go-pugleaf/internal/history"
)

var appVersion = "development"

func main() {
	data := flag.String("data", "data", "directory containing history/")
	addr := flag.String("listen", "127.0.0.1:49119", "HTTP listen address")
	password := flag.String("password-file", "", "file containing the shared password")
	cert := flag.String("tls-cert", "", "TLS certificate chain")
	key := flag.String("tls-key", "", "TLS key")
	flag.Parse()
	if (*cert == "") != (*key == "") {
		log.Fatal("supply both TLS files")
	}
	b, err := os.ReadFile(*password)
	if err != nil {
		log.Fatal(err)
	}
	handler, err := history.OpenHistoryServer(filepath.Join(*data, "history"), strings.TrimSpace(string(b)), appVersion)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Addr: *addr, Handler: handler, ReadTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 16384}
	done := make(chan error, 1)
	go func() {
		if *cert != "" {
			done <- srv.ListenAndServeTLS(*cert, *key)
		} else {
			done <- srv.ListenAndServe()
		}
	}()
	select {
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := srv.Shutdown(drain); err != nil {
			log.Fatal(err)
		}
	case err = <-done:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	}
	if err = errors.Join(err, handler.Close()); err != nil {
		log.Fatal(err)
	}
}
