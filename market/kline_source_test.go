package market

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"nofx/internal/apischeduler"
)

func withKlineTransport(t *testing.T, transport http.RoundTripper) {
	t.Helper()
	oldClient, oldTransport := binanceKlineClient, http.DefaultTransport
	binanceKlineClient = &http.Client{Transport: transport, Timeout: time.Second}
	http.DefaultTransport = transport
	t.Cleanup(func() { binanceKlineClient, http.DefaultTransport = oldClient, oldTransport })
}

func TestBinanceLiveAndPaperKlinesUseOfficialFutures(t *testing.T) {
	for _, exchange := range []string{"binance", "binance_paper"} {
		t.Run(exchange, func(t *testing.T) {
			calls := 0
			withKlineTransport(t, quoteTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "fapi.binance.com" || r.URL.Path != "/fapi/v1/klines" {
					t.Fatalf("unexpected candle source: %s", r.URL)
				}
				if r.URL.Query().Get("symbol") != "AGTUSDT" || r.URL.Query().Get("interval") != "15m" || r.URL.Query().Get("limit") != "200" {
					t.Fatalf("wrong candle request: %s", r.URL)
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`[[1796773500000,"0.037","0.039","0.036","0.038","1000",1796774399999]]`))}, nil
			}))
			candles, err := getKlinesFor("AGTUSDT", "15m", exchange, 200)
			if err != nil || len(candles) != 1 || candles[0].Close != 0.038 || candles[0].OpenTime != 1796773500000 {
				t.Fatalf("candles=%+v error=%v", candles, err)
			}
			// The shared scheduler may reuse the immediately preceding public read.
			if calls > 1 {
				t.Fatalf("unexpected retry count: %d", calls)
			}
		})
	}
}

func TestPrimaryCandleFetchErrorPreservesCause(t *testing.T) {
	withKlineTransport(t, quoteTransport(func(r *http.Request) (*http.Response, error) {
		return nil, apischeduler.ErrQueueTimeout
	}))
	_, err := GetWithTimeframesFor("ALLOUSDT", "binance_paper", []string{"15m"}, "15m", 60)
	if !errors.Is(err, apischeduler.ErrQueueTimeout) || !strings.Contains(fmt.Sprint(err), "K-line fetch failed") {
		t.Fatalf("lost upstream cause: %v", err)
	}
}

func TestPrimaryCandleEmptyResponseIsDistinctFromFetchError(t *testing.T) {
	withKlineTransport(t, quoteTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`[]`))}, nil
	}))
	_, err := GetWithTimeframesFor("EMPTYUSDT", "binance", []string{"15m"}, "15m", 60)
	if err == nil || !strings.Contains(err.Error(), "K-line data is empty") ||
		!errors.Is(err, ErrPrimaryTimeframeCandlesEmpty) || errors.Is(err, apischeduler.ErrQueueTimeout) {
		t.Fatalf("empty response misclassified: %v", err)
	}
}

func TestInvalidBinanceSymbolRetainsCoinAnkHistory(t *testing.T) {
	var hosts []string
	withKlineTransport(t, quoteTransport(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host)
		status, body := 200, `{"success":true,"data":[[1796773500000,1796774399999,0.037,0.038,0.039,0.036,1000,38,20]]}`
		if r.URL.Host == "fapi.binance.com" {
			status, body = 400, `{"code":-1121,"msg":"Invalid symbol."}`
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	candles, err := getKlinesFor("HISTORYUSDT", "15m", "binance_paper", 200)
	if err != nil || len(candles) != 1 || candles[0].Close != 0.038 {
		t.Fatalf("historical fallback: candles=%+v err=%v", candles, err)
	}
	if len(hosts) != 2 || hosts[0] != "fapi.binance.com" || hosts[1] != "api.coinank.com" {
		t.Fatalf("unexpected fallback path: %v", hosts)
	}
}
