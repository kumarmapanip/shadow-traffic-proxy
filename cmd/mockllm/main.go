// Command mockllm is a configurable stand-in for an LLM endpoint. It
// answers POST /v1/chat/completions with a fixed payload after an optional
// delay, which makes it easy to simulate slow or divergent models.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"time"
)

func main() {
	addr := flag.String("addr", ":9001", "listen address")
	name := flag.String("name", "mock", "instance name for logs")
	delay := flag.Duration("delay", 0, "artificial response delay")
	payload := flag.String("payload", `{"answer": 1}`, "raw response body (may include fences or prose)")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if *delay > 0 {
			// Honour client cancellation like a real server would.
			select {
			case <-time.After(*delay):
			case <-r.Context().Done():
				log.Printf("[%s] request cancelled during delay", *name)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, *payload)
		log.Printf("[%s] served response (delay=%s)", *name, *delay)
	})

	log.Printf("[%s] mock LLM listening on %s (delay=%s)", *name, *addr, *delay)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
