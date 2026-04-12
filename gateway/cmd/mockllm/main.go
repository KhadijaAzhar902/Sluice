// Command mockllm runs a fake Anthropic Messages API for load tests and local
// development. See package mockllm for the prompt markers it understands.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"sluice/gateway/internal/mockllm"
)

func main() {
	addr := flag.String("addr", ":9090", "listen address")
	ttft := flag.Duration("ttft", 150*time.Millisecond, "delay before the first token")
	rate := flag.Int("token-rate", 0, "streamed tokens per second (0 = no delay)")
	words := flag.Int("words", 40, "words per answer")
	errRate := flag.Float64("error-rate", 0, "fraction of requests answered with 529")
	name := flag.String("name", "", "suffix added to the reported model name")
	flag.Parse()

	h := mockllm.New(mockllm.Options{TTFT: *ttft, TokenRate: *rate, Words: *words, ErrorRate: *errRate, Name: *name})
	mux := http.NewServeMux()
	mux.Handle("/v1/messages", h)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	slog.Info("mock upstream listening", "addr", *addr, "ttft", *ttft, "token_rate", *rate, "error_rate", *errRate)
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}
