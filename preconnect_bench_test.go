package req

import (
    "context"
    "net/http"
    "net/http/httptest"
    "testing"
)

func BenchmarkFirstRequest_H1_NoPreconnect(b *testing.B) {
    ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(200)
    }))
    defer ts.Close()
    b.ReportAllocs()
    for i := 0; i < b.N; i++ {
        c := C()
        b.StartTimer()
        resp := c.Get(ts.URL).Do(context.Background())
        b.StopTimer()
        if resp.Err != nil {
            b.Fatal(resp.Err)
        }
    }
}

func BenchmarkFirstRequest_H1_Preconnect(b *testing.B) {
    ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(200)
    }))
    defer ts.Close()
    b.ReportAllocs()
    for i := 0; i < b.N; i++ {
        c := C()
        if err := c.Preconnect(context.Background(), ts.URL, PreconnectOptions{Protocol: ProtocolH1, Conns: 1}); err != nil {
            b.Fatal(err)
        }
        b.StartTimer()
        resp := c.Get(ts.URL).Do(context.Background())
        b.StopTimer()
        if resp.Err != nil {
            b.Fatal(resp.Err)
        }
    }
}

func BenchmarkFirstRequest_H2_NoPreconnect(b *testing.B) {
    hs := newH2TLSServer(&testing.T{})
    defer hs.Close()
    b.ReportAllocs()
    for i := 0; i < b.N; i++ {
        c := C()
        b.StartTimer()
        resp := c.Get(hs.URL).Do(context.Background())
        b.StopTimer()
        if resp.Err != nil {
            b.Fatal(resp.Err)
        }
    }
}

func BenchmarkFirstRequest_H2_Preconnect(b *testing.B) {
    hs := newH2TLSServer(&testing.T{})
    defer hs.Close()
    b.ReportAllocs()
    for i := 0; i < b.N; i++ {
        c := C()
        if err := c.Preconnect(context.Background(), hs.URL, PreconnectOptions{Protocol: ProtocolH2, Conns: 1}); err != nil {
            b.Fatal(err)
        }
        b.StartTimer()
        resp := c.Get(hs.URL).Do(context.Background())
        b.StopTimer()
        if resp.Err != nil {
            b.Fatal(resp.Err)
        }
    }
}
