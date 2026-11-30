package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

const listenAddr = ":9000"
const checkInterval = 2 * time.Second
const requestTimeout = 2 * time.Second
const maxLag = 2

type node struct {
	url     string
	height  uint64
	healthy bool
	reason  string
}

var nodes []*node
var mu sync.Mutex
var next int
var client = &http.Client{Timeout: requestTimeout}

func blockNumber(url string) (uint64, error) {
	body := []byte(`{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}`)
	resp, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	var out struct {
		Result string `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Result == "" {
		return 0, fmt.Errorf("응답에 result 없음")
	}
	return strconv.ParseUint(out.Result[2:], 16, 64)
}

func healthLoop() {
	for {
		heights := make([]uint64, len(nodes))
		errs := make([]error, len(nodes))
		for i, n := range nodes {
			heights[i], errs[i] = blockNumber(n.url)
		}

		var best uint64
		for i := range nodes {
			if errs[i] == nil && heights[i] > best {
				best = heights[i]
			}
		}

		mu.Lock()
		for i, n := range nodes {
			was, wasReason := n.healthy, n.reason
			switch {
			case errs[i] != nil:
				n.healthy, n.reason = false, "응답 없음: "+errs[i].Error()
			case best-heights[i] > maxLag:
				n.height = heights[i]
				n.healthy, n.reason = false, fmt.Sprintf(
					"뒤처짐: %d (최고 %d)", heights[i], best)
			default:
				n.height = heights[i]
				n.healthy, n.reason = true, ""
			}
			if was != n.healthy || wasReason != n.reason {
				if n.healthy {
					log.Printf("[health] %s 복귀 (블록 %d)", n.url, n.height)
				} else {
					log.Printf("[health] %s 제외 - %s", n.url, n.reason)
				}
			}
		}
		mu.Unlock()
		time.Sleep(checkInterval)
	}
}

func pick(tried map[*node]bool) *node {
	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < len(nodes); i++ {
		n := nodes[(next+i)%len(nodes)]
		if n.healthy && !tried[n] {
			next = (next + i + 1) % len(nodes)
			return n
		}
	}
	return nil
}

func handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	tried := map[*node]bool{}
	for attempt := 1; attempt <= len(nodes); attempt++ {
		n := pick(tried)
		if n == nil {
			break
		}
		tried[n] = true

		resp, err := client.Post(n.url, "application/json", bytes.NewReader(body))
		if err != nil || resp.StatusCode >= 500 {
			log.Printf("[proxy] %s 실패 (%d번째 시도) - 다른 노드로",
				n.url, attempt)
			if resp != nil {
				resp.Body.Close()
			}
			continue
		}
		log.Printf("[proxy] -> %s", n.url)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
		resp.Body.Close()
		return
	}
	log.Printf("[proxy] 보낼 수 있는 노드가 없음")
	http.Error(w, `{"error":"no healthy node"}`, http.StatusServiceUnavailable)
}

// GET /status: 노드별 URL, 건강 여부, 블록 높이, 제외 이유를 JSON으로 보여준다
func status(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	type nodeStatus struct {
		URL     string `json:"url"`
		Healthy bool   `json:"healthy"`
		Height  uint64 `json:"height"`
		Reason  string `json:"reason"`
	}
	mu.Lock()
	out := make([]nodeStatus, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, nodeStatus{
			URL:     n.url,
			Healthy: n.healthy,
			Height:  n.height,
			Reason:  n.reason,
		})
	}
	mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func main() {
	if len(os.Args) < 3 {
		fmt.Println("사용법: go run main.go http://127.0.0.1:포트1 http://127.0.0.1:포트2")
		os.Exit(1)
	}
	for _, u := range os.Args[1:] {
		nodes = append(nodes, &node{url: u, healthy: true})
	}
	go healthLoop()
	log.Printf("게이트웨이 시작 %s, 노드 %d개", listenAddr, len(nodes))
	http.HandleFunc("/status", status)
	http.HandleFunc("/", handle)
	log.Fatal(http.ListenAndServe(listenAddr, nil))
}
