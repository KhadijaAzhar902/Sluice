// Command loadgen drives the gateway with concurrent chat requests and reports
// throughput and latency percentiles. Streaming mode also measures time to first token.
//
//	loadgen -url http://localhost:8080 -key sk-sluice-... -model smart -c 200 -d 30s [-stream]
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type result struct {
	latency time.Duration
	ttft    time.Duration
	status  int
	err     bool
}

func main() {
	url := flag.String("url", "http://localhost:8080", "gateway base URL")
	key := flag.String("key", os.Getenv("SLUICE_API_KEY"), "API key")
	model := flag.String("model", "smart", "model alias")
	conc := flag.Int("c", 50, "concurrent clients")
	dur := flag.Duration("d", 20*time.Second, "test duration")
	stream := flag.Bool("stream", false, "use streaming requests")
	maxTokens := flag.Int("max-tokens", 256, "max_tokens per request")
	unique := flag.Bool("unique", true, "make every prompt unique (defeats the response cache)")
	jsonOut := flag.Bool("json", false, "print the summary as JSON")
	flag.Parse()

	tr := &http.Transport{
		MaxIdleConns: *conc * 2, MaxIdleConnsPerHost: *conc * 2, IdleConnTimeout: 90 * time.Second,
		DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	}
	client := &http.Client{Transport: tr, Timeout: 2 * time.Minute}
	ctx, cancel := context.WithTimeout(context.Background(), *dur)
	defer cancel()

	var seq atomic.Int64
	results := make(chan result, 4096)
	var wg sync.WaitGroup
	for range *conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				n := seq.Add(1)
				prompt := "Summarize what an API gateway does."
				if *unique {
					prompt = fmt.Sprintf("Request %d: summarize what an API gateway does.", n)
				}
				results <- one(ctx, client, *url, *key, *model, prompt, *maxTokens, *stream)
			}
		}()
	}
	go func() { wg.Wait(); close(results) }()

	var all []result
	start := time.Now()
	for r := range results {
		all = append(all, r)
	}
	elapsed := time.Since(start)
	summarize(all, elapsed, *conc, *stream, *jsonOut)
}

func one(ctx context.Context, c *http.Client, url, key, model, prompt string, maxTokens int, stream bool) result {
	body, _ := json.Marshal(map[string]any{
		"model": model, "max_tokens": maxTokens, "stream": stream,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return result{err: true, status: -1} // cut off by the end of the test
		}
		return result{err: true}
	}
	defer resp.Body.Close()
	r := result{status: resp.StatusCode}
	if !stream || resp.StatusCode != 200 {
		io.Copy(io.Discard, resp.Body)
		r.latency = time.Since(start)
		r.err = resp.StatusCode != 200
		return r
	}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if r.ttft == 0 && strings.Contains(line, `"content"`) {
			r.ttft = time.Since(start)
		}
		if line == "data: [DONE]" {
			break
		}
	}
	r.latency = time.Since(start)
	if sc.Err() != nil && ctx.Err() != nil {
		return result{err: true, status: -1} // stream cut off by the end of the test
	}
	r.err = sc.Err() != nil
	return r
}

func pct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	return d[min(len(d)-1, int(p*float64(len(d)-1)+0.5))]
}

func summarize(all []result, elapsed time.Duration, conc int, stream, asJSON bool) {
	var lat, ttft []time.Duration
	statuses := map[int]int{}
	errs := 0
	for _, r := range all {
		if r.status == -1 {
			continue
		}
		statuses[r.status]++
		if r.err {
			errs++
			continue
		}
		lat = append(lat, r.latency)
		if r.ttft > 0 {
			ttft = append(ttft, r.ttft)
		}
	}
	slices.Sort(lat)
	slices.Sort(ttft)
	ok := len(lat)
	out := map[string]any{
		"concurrency": conc, "stream": stream, "seconds": elapsed.Seconds(),
		"requests": ok + errs, "ok": ok, "errors": errs, "rps": float64(ok) / elapsed.Seconds(),
		"p50_ms": ms(pct(lat, .5)), "p95_ms": ms(pct(lat, .95)), "p99_ms": ms(pct(lat, .99)), "max_ms": ms(pct(lat, 1)),
		"statuses": statuses,
	}
	if stream {
		out["ttft_p50_ms"], out["ttft_p95_ms"], out["ttft_p99_ms"] = ms(pct(ttft, .5)), ms(pct(ttft, .95)), ms(pct(ttft, .99))
	}
	if asJSON {
		json.NewEncoder(os.Stdout).Encode(out)
		return
	}
	fmt.Printf("%d clients, %.1fs, stream=%v\n", conc, elapsed.Seconds(), stream)
	fmt.Printf("requests %d  ok %d  errors %d  statuses %v\n", ok+errs, ok, errs, statuses)
	fmt.Printf("throughput %.0f req/s\n", out["rps"])
	fmt.Printf("latency  p50 %.1f ms  p95 %.1f ms  p99 %.1f ms  max %.1f ms\n", out["p50_ms"], out["p95_ms"], out["p99_ms"], out["max_ms"])
	if stream {
		fmt.Printf("ttft     p50 %.1f ms  p95 %.1f ms  p99 %.1f ms\n", out["ttft_p50_ms"], out["ttft_p95_ms"], out["ttft_p99_ms"])
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
