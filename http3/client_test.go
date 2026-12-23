package http3

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/qpack"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3/qlog"
	"github.com/quic-go/quic-go/qlogwriter"
	"github.com/quic-go/quic-go/quicvarint"
	"github.com/quic-go/quic-go/testutils/events"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestClientSettings(t *testing.T) {
	t.Run("enable datagrams", func(t *testing.T) {
		testClientSettings(t, true, nil)
	})
	t.Run("additional settings", func(t *testing.T) {
		testClientSettings(t, false, map[uint64]uint64{13: 37})
	})
}

func testClientSettings(t *testing.T, enableDatagrams bool, other map[uint64]uint64) {
	tr := &Transport{
		EnableDatagrams:    enableDatagrams,
		AdditionalSettings: other,
	}

	var eventRecorder events.Recorder
	clientConn, serverConn := newConnPair(t, withClientRecorder(&eventRecorder))
	cc := tr.NewClientConn(clientConn)
	require.Equal(t, clientConn.LocalAddr(), cc.LocalAddr())
	require.Equal(t, clientConn.RemoteAddr(), cc.RemoteAddr())

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	str, err := serverConn.AcceptUniStream(ctx)
	require.NoError(t, err)

	str.SetReadDeadline(time.Now().Add(time.Second))
	typ, err := quicvarint.Read(quicvarint.NewReader(str))
	require.NoError(t, err)
	require.EqualValues(t, streamTypeControlStream, typ)
	fp := (&frameParser{r: str})
	f, err := fp.ParseNext(nil)
	require.NoError(t, err)
	require.IsType(t, &settingsFrame{}, f)
	settingsFrame := f.(*settingsFrame)
	require.Equal(t, settingsFrame.Datagram, enableDatagrams)
	require.Equal(t, settingsFrame.Other, other)

	datagramValue := int64(-1)
	if enableDatagrams {
		datagramValue = 1
	}
	require.Equal(t,
		[]qlogwriter.Event{
			qlog.FrameCreated{
				StreamID: str.StreamID(),
				Raw:      qlog.RawInfo{Length: 10, PayloadLength: qlog.OmitLength},
				Frame: qlog.Frame{
					Frame: qlog.SettingsFrame{
						MaxFieldSectionSize: defaultMaxResponseHeaderBytes,
						Datagram:            datagramValue,
						ExtendedConnect:     -1,
						Other:               other,
					},
				},
			},
		},
		filterQlogEventsForFrame(eventRecorder.Events(qlog.FrameCreated{}), qlog.SettingsFrame{}),
	)
	require.Equal(t,
		[]qlogwriter.Event{
			qlog.StreamTypeSet{
				Initiator:  qlog.InitiatorLocal,
				StreamID:   str.StreamID(),
				StreamType: qlog.StreamTypeControl,
			},
		},
		eventRecorder.Events(qlog.StreamTypeSet{}),
	)
}

func encodeResponse(t *testing.T, status int) []byte {
	t.Helper()

	mockCtrl := gomock.NewController(t)
	buf := &bytes.Buffer{}
	rstr := NewMockDatagramStream(mockCtrl)
	rstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	rstr.EXPECT().Write(gomock.Any()).DoAndReturn(buf.Write).AnyTimes()
	rw := newResponseWriter(newStream(rstr, nil, nil, nil), nil, http.MethodGet, nil)
	rw.WriteHeader(status)
	rw.Flush()
	return buf.Bytes()
}

func TestClientRequest(t *testing.T) {
	t.Run("GET", func(t *testing.T) {
		rsp := testClientRequest(t, false, http.MethodGet, encodeResponse(t, http.StatusTeapot))
		require.Equal(t, http.StatusTeapot, rsp.StatusCode)
		require.Equal(t, "HTTP/3.0", rsp.Proto)
		require.Equal(t, 3, rsp.ProtoMajor)
		require.NotNil(t, rsp.Request)
	})

	t.Run("GET 0-RTT", func(t *testing.T) {
		rsp := testClientRequest(t, true, http.MethodGet, encodeResponse(t, http.StatusOK))
		require.Equal(t, http.StatusOK, rsp.StatusCode)
	})

	t.Run("HEAD", func(t *testing.T) {
		rsp := testClientRequest(t, false, http.MethodHead, encodeResponse(t, http.StatusTeapot))
		require.Equal(t, http.StatusTeapot, rsp.StatusCode)
	})

	t.Run("HEAD 0-RTT", func(t *testing.T) {
		rsp := testClientRequest(t, true, http.MethodHead, encodeResponse(t, http.StatusOK))
		require.Equal(t, http.StatusOK, rsp.StatusCode)
	})
}

func testClientRequest(t *testing.T, use0RTT bool, method string, rspBytes []byte) *http.Response {
	clientConn, serverConn := newConnPair(t)

	reqMethod := method
	if use0RTT {
		switch method {
		case http.MethodGet:
			reqMethod = MethodGet0RTT
		case http.MethodHead:
			reqMethod = MethodHead0RTT
		}
	}
	req, err := http.NewRequest(reqMethod, "http://quic-go.net", nil)
	require.NoError(t, err)

	type result struct {
		rsp *http.Response
		err error
	}
	resultChan := make(chan result, 1)
	go func() {
		cc := (&Transport{}).NewClientConn(clientConn)
		rsp, err := cc.RoundTrip(req)
		resultChan <- result{rsp: rsp, err: err}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	str, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)
	str.SetReadDeadline(time.Now().Add(time.Second))

	hfs := decodeHeader(t, str)
	require.Equal(t, []string{method}, hfs[":method"])

	_, err = str.Write(rspBytes)
	require.NoError(t, err)

	var res result
	select {
	case res = <-resultChan:
		require.NoError(t, res.err)
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}

	// make sure the http.Request.Method value was not modified
	if use0RTT {
		switch reqMethod {
		case MethodGet0RTT:
			require.Equal(t, req.Method, MethodGet0RTT)
		case MethodHead0RTT:
			require.Equal(t, req.Method, MethodHead0RTT)
		}
	}
	return res.rsp
}

func randomString(length int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, length)
	for i := range b {
		n := mrand.IntN(len(alphabet))
		b[i] = alphabet[n]
	}
	return string(b)
}

func TestClientRequestError(t *testing.T) {
	clientConn, serverConn := newConnPair(t)

	req, err := http.NewRequest(http.MethodGet, "http://quic-go.net", nil)
	require.NoError(t, err)
	for range 1000 {
		req.Header.Add(randomString(50), randomString(50))
	}

	type result struct {
		rsp *http.Response
		err error
	}
	resultChan := make(chan result, 1)
	go func() {
		cc := (&Transport{}).NewClientConn(clientConn)
		rsp, err := cc.RoundTrip(req)
		resultChan <- result{rsp: rsp, err: err}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	str, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)
	str.CancelRead(quic.StreamErrorCode(ErrCodeExcessiveLoad))

	_, err = str.Write(encodeResponse(t, http.StatusTeapot))
	require.NoError(t, err)

	var res result
	select {
	case res = <-resultChan:
		require.NoError(t, res.err)
		require.Equal(t, http.StatusTeapot, res.rsp.StatusCode)
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

// A request whose header can't be encoded is never sent, so no response can be waited for.
func TestClientRequestEncodingError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(*http.Request)
		err    string
	}{
		{name: "Host", modify: func(r *http.Request) { r.Host = "a b" }, err: "http3: invalid Host header"},
		{name: "URL.Opaque", modify: func(r *http.Request) { r.URL.Opaque = "a b" }, err: "invalid request :path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientConn, _ := newConnPair(t)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://quic-go.net", nil)
			require.NoError(t, err)
			tc.modify(req)

			_, err = (&Transport{}).NewClientConn(clientConn).RoundTrip(req)
			require.ErrorContains(t, err, tc.err)
		})
	}
}

// http.NoBody is sent like a nil body, unless trailers need to follow it.
func TestClientRequestWithNoBody(t *testing.T) {
	clientConn, serverConn := newConnPair(t)
	trailers := make(chan http.Header, 1)
	s := &Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		trailers <- r.Trailer
	})}
	go s.ServeQUICConn(serverConn)
	defer s.Close()
	cc := (&Transport{}).NewClientConn(clientConn)

	// roundTrip returns the stack of the goroutine that finished writing the request
	roundTrip := func(trailer http.Header) string {
		wrote := make(chan string, 1)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			WroteRequest: func(httptrace.WroteRequestInfo) { wrote <- string(debug.Stack()) },
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://quic-go.net", http.NoBody)
		require.NoError(t, err)
		req.Trailer = trailer
		rsp, err := cc.RoundTrip(req)
		require.NoError(t, err)
		require.NoError(t, rsp.Body.Close())
		select {
		case onRequestPath := <-wrote:
			return onRequestPath
		case <-ctx.Done():
			t.Fatal("the WroteRequest trace callback wasn't called")
			return ""
		}
	}

	require.Contains(t, roundTrip(nil), "(*ClientConn).RoundTrip(")
	require.Empty(t, <-trailers)
	roundTrip(http.Header{"Foo": {"bar"}})
	require.Equal(t, http.Header{"Foo": {"bar"}}, <-trailers)
}

func TestClientResponseValidation(t *testing.T) {
	t.Run("HEADERS frame too large", func(t *testing.T) {
		require.ErrorContains(t,
			testClientResponseValidation(t,
				&Transport{MaxResponseHeaderBytes: 1337},
				(&headersFrame{Length: 1338}).Append(nil),
				quic.StreamErrorCode(ErrCodeFrameError),
			),
			"http3: HEADERS frame too large",
		)
	})

	t.Run("invalid headers", func(t *testing.T) {
		headerBuf := &bytes.Buffer{}
		enc := qpack.NewEncoder(headerBuf)
		// not a valid response pseudo header
		require.NoError(t, enc.WriteField(qpack.HeaderField{Name: ":method", Value: "GET"}))
		require.NoError(t, enc.Close())
		b := (&headersFrame{Length: uint64(headerBuf.Len())}).Append(nil)
		b = append(b, headerBuf.Bytes()...)

		require.ErrorContains(t,
			testClientResponseValidation(t, &Transport{}, b, quic.StreamErrorCode(ErrCodeMessageError)),
			"invalid response pseudo header",
		)
	})
}

func testClientResponseValidation(t *testing.T, tr *Transport, rsp []byte, expectedReset quic.StreamErrorCode) error {
	clientConn, serverConn := newConnPair(t)

	cc := tr.NewClientConn(clientConn)
	errChan := make(chan error)
	go func() {
		_, err := cc.RoundTrip(httptest.NewRequest(http.MethodGet, "http://quic-go.net", nil))
		errChan <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	str, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)
	_, err = str.Write(rsp)
	require.NoError(t, err)

	select {
	case err := <-errChan:
		expectStreamWriteReset(t, str, expectedReset)
		// The client closes the stream after sending the request,
		// so we need to wait for the RESET_STREAM frame to be received.
		time.Sleep(scaleDuration(10 * time.Millisecond))
		expectStreamReadReset(t, str, expectedReset)
		return err
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
	panic("unreachable")
}

func TestClientRequestLengthLimit(t *testing.T) {
	clientConn, serverConn := newConnPair(t)

	cc := (&Transport{}).NewClientConn(clientConn)
	errChan := make(chan error)
	body := bytes.NewBufferString("request body")
	go func() {
		req := httptest.NewRequest(http.MethodPost, "http://quic-go.net", body)
		req.ContentLength = 8
		_, err := cc.RoundTrip(req)
		errChan <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	str, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)

	_, err = io.ReadAll(str)
	var strErr *quic.StreamError
	require.ErrorAs(t, err, &strErr)
	require.Equal(t, quic.StreamErrorCode(ErrCodeRequestCanceled), strErr.ErrorCode)

	_, err = str.Write(encodeResponse(t, http.StatusTeapot))
	require.NoError(t, err)

	select {
	case err := <-errChan:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

func TestClientExtendedConnect(t *testing.T) {
	t.Run("enabled", func(t *testing.T) {
		testClientExtendedConnect(t, true)
	})

	t.Run("disabled", func(t *testing.T) {
		testClientExtendedConnect(t, false)
	})
}

func testClientExtendedConnect(t *testing.T, enabled bool) {
	clientConn, serverConn := newConnPair(t)

	cc := (&Transport{}).NewClientConn(clientConn)
	req, err := http.NewRequest(http.MethodConnect, "http://quic-go.net", nil)
	require.NoError(t, err)
	req.Proto = "connect"

	errChan := make(chan error)
	go func() {
		_, err := cc.RoundTrip(req)
		errChan <- err
	}()

	select {
	case <-errChan:
		t.Fatal("RoundTrip should have blocked until SETTINGS were received")
	case <-time.After(scaleDuration(10 * time.Millisecond)):
	}

	// now send the SETTINGS
	settingsStr, err := serverConn.OpenUniStream()
	require.NoError(t, err)
	settingsStr.SetWriteDeadline(time.Now().Add(time.Second))
	settingsFrame := &settingsFrame{ExtendedConnect: enabled}
	_, err = settingsStr.Write(settingsFrame.Append(quicvarint.Append(nil, streamTypeControlStream)))
	require.NoError(t, err)

	select {
	case <-cc.ReceivedSettings():
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for settings")
	}
	settings := cc.Settings()
	require.Equal(t, enabled, settings.EnableExtendedConnect)

	if enabled {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		str, err := serverConn.AcceptStream(ctx)
		require.NoError(t, err)
		str.CancelRead(1337)
		str.CancelWrite(1337)
	}

	select {
	case err := <-errChan:
		if enabled {
			require.ErrorIs(t, err, &Error{Remote: true, ErrorCode: 1337})
		} else {
			require.EqualError(t, err, "http3: server didn't enable Extended CONNECT")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

func TestClientExtendedConnectCancelBeforeSettings(t *testing.T) {
	clientConn, _ := newConnPair(t)

	cc := (&Transport{}).NewClientConn(clientConn)
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodConnect, "http://quic-go.net", nil)
	require.NoError(t, err)
	req.Proto = "connect"

	errChan := make(chan error)
	go func() {
		_, err := cc.RoundTrip(req)
		errChan <- err
	}()

	select {
	case <-errChan:
		t.Fatal("RoundTrip should have blocked until SETTINGS were received")
	case <-time.After(scaleDuration(10 * time.Millisecond)):
	}

	cancel()
	select {
	case err := <-errChan:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
}

func TestClientRejectsDatagrams(t *testing.T) {
	clientConn, serverConn := newConnPair(t, withDatagrams())
	cc := (&Transport{EnableDatagrams: true}).NewClientConn(clientConn)
	controlStr, err := serverConn.OpenUniStream()
	require.NoError(t, err)
	_, err = controlStr.Write((&settingsFrame{Datagram: true}).Append(quicvarint.Append(nil, streamTypeControlStream)))
	require.NoError(t, err)

	str, err := cc.OpenRequestStream(context.Background())
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://quic-go.net", nil)
	require.NoError(t, err)
	require.NoError(t, str.SendRequestHeader(req))
	serverStr, err := serverConn.AcceptStream(context.Background())
	require.NoError(t, err)
	require.NoError(t, serverConn.SendDatagram(quicvarint.Append(nil, uint64(serverStr.StreamID()/4))))
	expectStreamWriteReset(t, serverStr, quic.StreamErrorCode(ErrCodeDatagramError))
}

func TestClient1xxHandling(t *testing.T) {
	t.Run("a few early hints", func(t *testing.T) {
		testClient1xxHandling(t, max1xxResponses, false)
	})
	t.Run("too many early hints", func(t *testing.T) {
		testClient1xxHandling(t, max1xxResponses+1, true)
	})
}

func testClient1xxHandling(t *testing.T, numEarlyHints int, tooMany bool) {
	var rspBuf bytes.Buffer
	rstr := NewMockDatagramStream(gomock.NewController(t))
	rstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	rstr.EXPECT().Write(gomock.Any()).DoAndReturn(rspBuf.Write).AnyTimes()
	rw := newResponseWriter(newStream(rstr, nil, nil, nil), nil, http.MethodGet, nil)
	rw.header.Add("Link", "foo")
	rw.header.Add("Link", "bar")
	for range numEarlyHints {
		rw.WriteHeader(http.StatusEarlyHints)
	}
	rw.WriteHeader(http.StatusOK)
	rw.Flush()
	rspBytes := rspBuf.Bytes()

	clientConn, serverConn := newConnPair(t)

	type result struct {
		rsp *http.Response
		err error
	}
	resultChan := make(chan result, 1)
	go func() {
		cc := (&Transport{}).NewClientConn(clientConn)
		rsp, err := cc.RoundTrip(httptest.NewRequest(http.MethodGet, "http://quic-go.net", nil))
		resultChan <- result{rsp: rsp, err: err}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	str, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)

	// request headers
	hfs := decodeHeader(t, str)
	require.Equal(t, hfs[":method"], []string{http.MethodGet})

	_, err = str.Write(rspBytes)
	require.NoError(t, err)

	var rsp *http.Response
	select {
	case res := <-resultChan:
		if tooMany {
			require.EqualError(t, res.err, "http3: too many 1xx informational responses")
			return
		}
		require.NoError(t, res.err)
		rsp = res.rsp
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}

	require.Equal(t, []string{"foo", "bar"}, rsp.Header["Link"])
	require.Equal(t, http.StatusOK, rsp.StatusCode)
}

func TestClientGzip(t *testing.T) {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write([]byte("foobar"))
	w.Close()
	gzippedFoobar := buf.Bytes()

	t.Run("gzipped", func(t *testing.T) {
		testClientGzip(t, gzippedFoobar, []byte("foobar"), false, true, http.MethodGet, http.StatusOK)
	})
	t.Run("not gzipped", func(t *testing.T) {
		testClientGzip(t, []byte("foobar"), []byte("foobar"), false, false, http.MethodGet, http.StatusOK)
	})
	t.Run("disable compression", func(t *testing.T) {
		testClientGzip(t, gzippedFoobar, gzippedFoobar, true, true, http.MethodGet, http.StatusOK)
	})
	t.Run("successful CONNECT", func(t *testing.T) {
		rsp := testClientGzip(t, gzippedFoobar, gzippedFoobar, false, true, http.MethodConnect, http.StatusOK)
		require.Equal(t, "gzip", rsp.Header.Get("Content-Encoding"))
	})
	t.Run("failed CONNECT", func(t *testing.T) {
		testClientGzip(t, gzippedFoobar, []byte("foobar"), false, true, http.MethodConnect, http.StatusBadRequest)
	})
}

func TestClientConnectIgnoresContentLength(t *testing.T) {
	var hdr bytes.Buffer
	enc := qpack.NewEncoder(&hdr)
	require.NoError(t, enc.WriteField(qpack.HeaderField{Name: ":status", Value: "200"}))
	require.NoError(t, enc.WriteField(qpack.HeaderField{Name: "content-length", Value: "3"}))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	clientConn, serverConn := newConnPair(t)
	go func() {
		str, err := serverConn.AcceptStream(ctx)
		if err != nil {
			return
		}
		str.Write(append((&headersFrame{Length: uint64(hdr.Len())}).Append(nil), hdr.Bytes()...))
		str.Write(getDataFrame([]byte("foobar")))
		// only DATA frames are allowed once the CONNECT method has completed
		writeTrailers(str, http.Header{"Foo": {"bar"}}, str.StreamID(), nil)
		str.Close()
	}()

	req := httptest.NewRequestWithContext(ctx, http.MethodConnect, "http://quic-go.net", nil)
	rsp, err := (&Transport{}).NewClientConn(clientConn).RoundTrip(req)
	require.NoError(t, err)
	body, err := io.ReadAll(rsp.Body)
	require.ErrorContains(t, err, "HEADERS frame received on a CONNECT stream")
	require.Equal(t, []byte("foobar"), body)
}

func testClientGzip(t *testing.T,
	data []byte,
	expectedRsp []byte,
	transportDisableCompression bool,
	responseAddContentEncoding bool,
	method string,
	status int,
) *http.Response {
	var rspBuf bytes.Buffer
	rstr := NewMockDatagramStream(gomock.NewController(t))
	rstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	rstr.EXPECT().Write(gomock.Any()).DoAndReturn(rspBuf.Write).AnyTimes()
	rw := newResponseWriter(newStream(rstr, nil, nil, nil), nil, http.MethodGet, nil)
	rw.WriteHeader(status)
	if responseAddContentEncoding {
		rw.header.Add("Content-Encoding", "gzip")
	}
	rw.Write(data)
	rw.Flush()

	clientConn, serverConn := newConnPair(t)

	type result struct {
		rsp *http.Response
		err error
	}
	resultChan := make(chan result)
	go func() {
		cc := (&Transport{DisableCompression: transportDisableCompression}).NewClientConn(clientConn)
		rsp, err := cc.RoundTrip(httptest.NewRequest(method, "http://quic-go.net", nil))
		resultChan <- result{rsp: rsp, err: err}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	str, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)

	// request headers
	str.SetReadDeadline(time.Now().Add(time.Second))
	hfs := decodeHeader(t, str)
	if transportDisableCompression {
		require.NotContains(t, hfs, "accept-encoding")
	} else {
		require.Equal(t, hfs["accept-encoding"], []string{"gzip"})
	}

	_, err = str.Write(rspBuf.Bytes())
	require.NoError(t, err)
	require.NoError(t, str.Close())

	var rsp *http.Response
	select {
	case res := <-resultChan:
		require.NoError(t, res.err)
		rsp = res.rsp
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}

	require.Equal(t, status, rsp.StatusCode)
	body, err := io.ReadAll(rsp.Body)
	require.NoError(t, err)
	require.Equal(t, expectedRsp, body)
	return rsp
}

func TestClientRequestCancellation(t *testing.T) {
	clientConn, serverConn := newConnPair(t)

	requestCtx, requestCancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "http://quic-go.net", nil)
	require.NoError(t, err)

	type result struct {
		rsp *http.Response
		err error
	}
	resultChan := make(chan result)
	go func() {
		cc := (&Transport{}).NewClientConn(clientConn)
		rsp, err := cc.RoundTrip(req)
		resultChan <- result{rsp: rsp, err: err}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	str, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)

	_, err = str.Write(encodeResponse(t, http.StatusTeapot))
	require.NoError(t, err)

	select {
	case res := <-resultChan:
		require.NoError(t, res.err)
		require.Equal(t, http.StatusTeapot, res.rsp.StatusCode)
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
	requestCancel()

	expectStreamWriteReset(t, str, quic.StreamErrorCode(ErrCodeRequestCanceled))
}

// blockedBody is a request body. Its Read returns the data, or blocks until Close is called if there is none.
// It counts its Close calls: the client must close a request body once.
type blockedBody struct {
	data        io.Reader
	closeGate   chan struct{} // if set, Close blocks until the gate is closed
	closeEntry  chan struct{} // if closeGate is set, closed when Close is first called
	entryOnce   sync.Once
	closes      atomic.Int32
	readOnce    sync.Once
	unblockOnce sync.Once
	readStarted chan struct{}
	closed      chan struct{} // closed by the first Close
	secondClose chan struct{} // closed by the second Close
	readDone    chan struct{}
}

func newBlockedBody() *blockedBody {
	return &blockedBody{
		readStarted: make(chan struct{}),
		closed:      make(chan struct{}),
		secondClose: make(chan struct{}),
		readDone:    make(chan struct{}),
	}
}

func (b *blockedBody) Read(p []byte) (int, error) {
	if b.data != nil {
		return b.data.Read(p)
	}
	b.readOnce.Do(func() { close(b.readStarted) })
	<-b.closed
	defer close(b.readDone)
	return 0, io.ErrClosedPipe
}

func (b *blockedBody) Close() error {
	if b.closeGate != nil {
		b.entryOnce.Do(func() { close(b.closeEntry) })
		<-b.closeGate
	}
	switch b.closes.Add(1) {
	case 1:
		b.unblock()
	case 2:
		close(b.secondClose)
	}
	return nil
}

// unblock releases a blocked Read without counting as a Close call.
func (b *blockedBody) unblock() {
	b.unblockOnce.Do(func() { close(b.closed) })
}

// requireClosedOnce fails the test if the body gets a second Close call soon after the first.
func (b *blockedBody) requireClosedOnce(t *testing.T) {
	t.Helper()
	select {
	case <-b.secondClose:
		t.Fatal("the request body was closed twice")
	case <-time.After(scaleDuration(50 * time.Millisecond)):
	}
	require.EqualValues(t, 1, b.closes.Load())
}

// A Read of the request body that blocks must return when the request ends,
// after the response header arrived, or the goroutine sending the body never exits.
// The request ends when its context is canceled, or when the response is closed or fails.
func TestClientRequestEndInterruptsBlockedBodyRead(t *testing.T) {
	t.Run("context canceled", func(t *testing.T) {
		testClientBlockedBody(t, false, func(cancel context.CancelFunc, _ *http.Response, _ *quic.Stream) { cancel() })
	})
	t.Run("response body closed", func(t *testing.T) {
		testClientBlockedBody(t, false, func(_ context.CancelFunc, rsp *http.Response, _ *quic.Stream) { rsp.Body.Close() })
	})
	t.Run("peer stops reading the request", func(t *testing.T) {
		testClientBlockedBody(t, false, func(_ context.CancelFunc, _ *http.Response, str *quic.Stream) {
			str.CancelRead(quic.StreamErrorCode(ErrCodeNoError))
		})
	})
	t.Run("response body read fails", func(t *testing.T) {
		testClientBlockedBody(t, false, func(_ context.CancelFunc, rsp *http.Response, str *quic.Stream) {
			str.CancelWrite(quic.StreamErrorCode(ErrCodeInternalError))
			_, err := io.ReadAll(rsp.Body)
			require.Error(t, err)
		})
	})
}

// A response that ends cleanly doesn't end a request body that is still being sent:
// it continues until the application closes the response or cancels the request.
func TestClientResponseEOFKeepsBlockedBodyRead(t *testing.T) {
	t.Run("context canceled", func(t *testing.T) {
		testClientBlockedBody(t, true, func(cancel context.CancelFunc, _ *http.Response, _ *quic.Stream) { cancel() })
	})
	t.Run("response body closed", func(t *testing.T) {
		testClientBlockedBody(t, true, func(_ context.CancelFunc, rsp *http.Response, _ *quic.Stream) { rsp.Body.Close() })
	})
}

// testClientBlockedBody sends a request whose body blocks in Read, and answers with a response header.
// If eof is set, the server ends the response and the client reads it to its end, which must not unblock the body.
// end then ends the request, which must unblock the Read.
func testClientBlockedBody(t *testing.T, eof bool, end func(cancel context.CancelFunc, rsp *http.Response, str *quic.Stream)) {
	clientConn, serverConn := newConnPair(t)

	body := newBlockedBody()
	t.Cleanup(body.unblock) // don't leak the goroutine when the test fails
	requestCtx, requestCancel := context.WithCancel(context.Background())
	defer requestCancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, "http://quic-go.net", body)
	require.NoError(t, err)

	rspChan := make(chan *http.Response, 1)
	go func() {
		rsp, err := (&Transport{}).NewClientConn(clientConn).RoundTrip(req)
		if err != nil {
			t.Error(err)
		}
		rspChan <- rsp
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	str, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)
	_, err = str.Write(encodeResponse(t, http.StatusTeapot))
	require.NoError(t, err)

	var rsp *http.Response
	select {
	case rsp = <-rspChan:
		require.NotNil(t, rsp)
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for the response")
	}
	select {
	case <-body.readStarted:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for the body read")
	}

	if eof {
		require.NoError(t, str.Close())
		data, err := io.ReadAll(rsp.Body)
		require.NoError(t, err)
		require.Empty(t, data)
		select {
		case <-body.closed:
			t.Fatal("the response ended cleanly, but the request body was closed")
		case <-time.After(scaleDuration(50 * time.Millisecond)):
		}
	}

	end(requestCancel, rsp, str)
	select {
	case <-body.readDone:
	case <-time.After(time.Second):
		t.Fatal("the request ended, but its body read is still blocked")
	}
	body.requireClosedOnce(t)
}

// startUpload sends a request with body and gets a response header from the server.
// prep changes the request before it is sent. The test must set body.data, or the body blocks in Read.
// It returns the request, its response and the server's stream.
func startUpload(t *testing.T, body *blockedBody, prep func(*http.Request)) (*http.Request, *http.Response, *quic.Stream) {
	t.Helper()
	clientConn, serverConn := newConnPair(t)
	req, err := http.NewRequest(http.MethodPost, "http://quic-go.net", body)
	require.NoError(t, err)
	if prep != nil {
		prep(req)
	}

	rspChan := make(chan *http.Response, 1)
	go func() {
		rsp, err := (&Transport{}).NewClientConn(clientConn).RoundTrip(req)
		if err != nil {
			t.Error(err)
		}
		rspChan <- rsp
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	str, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)
	_, err = str.Write(encodeResponse(t, http.StatusOK))
	require.NoError(t, err)

	select {
	case rsp := <-rspChan:
		require.NotNil(t, rsp)
		return req, rsp, str
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for the response")
	}
	return nil, nil, nil
}

// uploadWithOpenResponse sends a request with a body that is read at once, and gets a response header.
// It returns once the client finished sending the body and closed it.
func uploadWithOpenResponse(t *testing.T, body *blockedBody) (*http.Request, *http.Response) {
	t.Helper()
	body.data = strings.NewReader("foo")
	req, rsp, _ := startUpload(t, body, nil)
	select {
	case <-body.closed:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for the client to close the request body")
	}
	return req, rsp
}

// The client closes a request body once, also when the application closes the response of a request that was sent.
func TestClientRequestBodyClosedOnce(t *testing.T) {
	body := newBlockedBody()
	_, rsp := uploadWithOpenResponse(t, body)
	require.NoError(t, rsp.Body.Close())
	body.requireClosedOnce(t)
}

// After the application closes the response, it can reuse the request with a new body.
// The client's goroutines of the first request must not close that body.
func TestClientRequestReuseKeepsNewBody(t *testing.T) {
	body := newBlockedBody()
	req, rsp := uploadWithOpenResponse(t, body)
	require.NoError(t, rsp.Body.Close())
	next := newBlockedBody()
	req.Body = next
	select {
	case <-next.closed:
		t.Fatal("the new request body was closed")
	case <-time.After(scaleDuration(50 * time.Millisecond)):
	}
}

// After the application closes the response, it can reuse the request.
// The goroutine that still sends the first request must not read the request again.
func TestClientRequestReuseKeepsSendingState(t *testing.T) {
	t.Run("trailer", func(t *testing.T) {
		body := newBlockedBody()
		body.data = strings.NewReader("foo")
		body.closeGate = make(chan struct{})
		body.closeEntry = make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(body.closeGate) }) }
		t.Cleanup(release) // don't leak the goroutine when the test fails

		req, rsp, str := startUpload(t, body, func(req *http.Request) {
			req.Trailer = http.Header{"X-Checksum": {"foo"}}
		})
		// The client sent the body and is about to close it. It sends the trailers afterwards.
		select {
		case <-body.closeEntry:
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for the client to close the request body")
		}
		require.NoError(t, rsp.Body.Close())
		req.Trailer = nil
		release()

		str.SetReadDeadline(time.Now().Add(time.Second))
		data, err := io.ReadAll(str)
		require.NoError(t, err)
		var headerFrames int
		fp := frameParser{r: bytes.NewReader(data)}
		for {
			f, err := fp.ParseNext(nil)
			if err != nil {
				require.ErrorIs(t, err, io.EOF)
				break
			}
			// ParseNext leaves the payload of HEADERS and DATA frames unread
			var payloadLen uint64
			switch f := f.(type) {
			case *headersFrame:
				headerFrames++
				payloadLen = f.Length
			case *dataFrame:
				payloadLen = f.Length
			}
			_, err = io.CopyN(io.Discard, fp.r, int64(payloadLen))
			require.NoError(t, err)
		}
		require.Equal(t, 2, headerFrames, "the request header and the trailers")
	})

	// The goroutine reads the content length when it starts. A write to the request then is a data race
	// that only the race detector reports.
	t.Run("content length", func(t *testing.T) {
		body := newBlockedBody()
		t.Cleanup(body.unblock) // don't leak the goroutine when the test fails
		req, rsp, _ := startUpload(t, body, func(req *http.Request) { req.ContentLength = 3 })
		require.NoError(t, rsp.Body.Close())
		req.ContentLength = 0
	})
}

// A request whose header can't be written, and whose response can't be read, is not closed by the client:
// the caller closes the body of a failed request (see Transport.RoundTripOpt).
func TestClientRequestHeaderWriteFailureLeavesBodyToCaller(t *testing.T) {
	clientConn, serverConn := newConnPair(t)
	body := newBlockedBody()
	body.data = strings.NewReader("foo")
	var closeConn sync.Once
	trace := &httptrace.ClientTrace{
		// called once the header write failed, before the client reads the response
		WroteRequest: func(httptrace.WroteRequestInfo) {
			closeConn.Do(func() { serverConn.CloseWithError(0, "") })
		},
	}
	ctx := httptrace.WithClientTrace(context.Background(), trace)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://quic-go.net", body)
	require.NoError(t, err)
	req.Header = http.Header{"Invalid Name": {"foo"}} // can't be encoded

	_, err = (&Transport{}).NewClientConn(clientConn).RoundTrip(req)
	require.Error(t, err)
	require.Zero(t, body.closes.Load(), "the client closed a request body it never sent")
}

func TestClientConnGoAway(t *testing.T) {
	t.Run("no active streams", func(t *testing.T) {
		testClientConnGoAway(t, false)
	})

	t.Run("active stream", func(t *testing.T) {
		testClientConnGoAway(t, true)
	})
}

func testClientConnGoAway(t *testing.T, withStream bool) {
	var clientEventRecorder events.Recorder
	clientConn, serverConn := newConnPair(t, withClientRecorder(&clientEventRecorder))

	cc := (&Transport{}).NewClientConn(clientConn)

	var str *RequestStream
	if withStream {
		s, err := cc.OpenRequestStream(context.Background())
		require.NoError(t, err)
		str = s
	}

	// server sends control stream with SETTINGS and GOAWAY
	b := quicvarint.Append(nil, streamTypeControlStream)
	b = (&settingsFrame{}).Append(b)
	b = (&goAwayFrame{StreamID: 8}).Append(b)
	controlStr, err := serverConn.OpenUniStream()
	require.NoError(t, err)
	_, err = controlStr.Write(b)
	require.NoError(t, err)

	// the connection should be closed after the stream is closed
	if withStream {
		select {
		case <-serverConn.Context().Done():
			t.Fatal("connection closed")
		case <-time.After(scaleDuration(10 * time.Millisecond)):
		}

		// GOAWAY allows the request that was already open to finish.
		str.Close()
		str.CancelRead(1337)
	}

	select {
	case <-serverConn.Context().Done():
		require.ErrorIs(t,
			context.Cause(serverConn.Context()),
			&quic.ApplicationError{Remote: true, ErrorCode: quic.ApplicationErrorCode(ErrCodeNoError)},
		)
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for close")
	}

	expectedLen, expectedPayloadLen := expectedFrameLength(t, &goAwayFrame{StreamID: 8})
	require.Equal(t,
		[]qlogwriter.Event{
			qlog.FrameParsed{
				StreamID: controlStr.StreamID(),
				Raw:      qlog.RawInfo{PayloadLength: expectedPayloadLen, Length: expectedLen},
				Frame:    qlog.Frame{Frame: qlog.GoAwayFrame{StreamID: 8}},
			},
		},
		filterQlogEventsForFrame(clientEventRecorder.Events(qlog.FrameParsed{}), qlog.GoAwayFrame{StreamID: 8}),
	)
}

func TestClientConnGoAwayConcurrent(t *testing.T) {
	clientConn, serverConn := newConnPair(t, withServerBidiStreamLimit(2)) // allows streams 0 and 4

	cc := (&Transport{}).NewClientConn(clientConn)

	// peer sends control stream with SETTINGS, but not GOAWAY yet
	b := quicvarint.Append(nil, streamTypeControlStream)
	b = (&settingsFrame{}).Append(b)
	controlStr, err := serverConn.OpenUniStream()
	require.NoError(t, err)
	_, err = controlStr.Write(b)
	require.NoError(t, err)

	select {
	case <-serverConn.Context().Done():
		t.Fatal("connection closed")
	case <-time.After(scaleDuration(10 * time.Millisecond)):
	}

	// Consume both streams the server allows, but keep their receive sides open.
	for range 2 {
		str, err := cc.OpenRequestStream(context.Background())
		require.NoError(t, err)
		require.NoError(t, str.Close())
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	sstr0, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)
	require.Equal(t, quic.StreamID(0), sstr0.StreamID())
	sstr4, err := serverConn.AcceptStream(ctx)
	require.NoError(t, err)
	require.Equal(t, quic.StreamID(4), sstr4.StreamID())

	// Both of these calls will block in OpenStreamSync.
	errChan := make(chan error, 2)
	for range 2 {
		go func() {
			str, err := cc.OpenRequestStream(context.Background())
			if err == nil {
				str.Close()
			}
			errChan <- err
		}()
	}

	select {
	case <-errChan:
		t.Fatal("OpenStreamSync calls should have blocked")
	case <-time.After(scaleDuration(10 * time.Millisecond)):
	}

	// Send a GOAWAY with a stream ID higher than the next stream ID.
	b = (&goAwayFrame{StreamID: 12}).Append(nil)
	_, err = controlStr.Write(b)
	require.NoError(t, err)

	// The GOAWAY stream ID only applies to requests already in flight. Even though
	// stream 8 would be below the limit, no new request stream may be opened.
	for range 2 {
		select {
		case err := <-errChan:
			require.ErrorIs(t, err, errGoAway)
		case <-time.After(time.Second):
			t.Fatal("timeout")
		}
	}

	// The streams opened before GOAWAY are not canceled.
	buf := make([]byte, 1)
	_, err = sstr0.Read(buf)
	require.ErrorIs(t, err, io.EOF)
	_, err = sstr4.Read(buf)
	require.ErrorIs(t, err, io.EOF)

	// Complete stream 0 to free stream credit, while stream 4 keeps the connection alive.
	require.NoError(t, sstr0.Close())

	// Calls made after receiving GOAWAY fail even when stream credit is available.
	openCtx, openCancel := context.WithTimeout(context.Background(), time.Second)
	defer openCancel()
	_, err = cc.OpenRequestStream(openCtx)
	require.ErrorIs(t, err, errGoAway)

	// In particular, the client didn't open and cancel stream 8 behind the caller's back.
	noStreamCtx, noStreamCancel := context.WithTimeout(context.Background(), scaleDuration(10*time.Millisecond))
	defer noStreamCancel()
	_, err = serverConn.AcceptStream(noStreamCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	require.NoError(t, sstr4.Close())
}

func TestClientConnGoAwayFailures(t *testing.T) {
	t.Run("invalid frame", func(t *testing.T) {
		b := (&settingsFrame{}).Append(nil)
		// 1337 is invalid value for the Extended CONNECT setting
		b = (&settingsFrame{Other: map[uint64]uint64{settingExtendedConnect: 1337}}).Append(b)
		testClientConnGoAwayFailures(t, b, nil, ErrCodeFrameError)
	})

	t.Run("not a GOAWAY", func(t *testing.T) {
		b := (&settingsFrame{}).Append(nil)
		// GOAWAY is the only allowed frame type after SETTINGS
		b = (&headersFrame{}).Append(b)
		testClientConnGoAwayFailures(t, b, nil, ErrCodeFrameUnexpected)
	})

	t.Run("stream closed before GOAWAY", func(t *testing.T) {
		testClientConnGoAwayFailures(t, (&settingsFrame{}).Append(nil), io.EOF, ErrCodeClosedCriticalStream)
	})

	t.Run("stream reset before GOAWAY", func(t *testing.T) {
		testClientConnGoAwayFailures(t,
			(&settingsFrame{}).Append(nil),
			&quic.StreamError{Remote: true, ErrorCode: 42},
			ErrCodeClosedCriticalStream,
		)
	})

	t.Run("invalid stream ID", func(t *testing.T) {
		data := (&settingsFrame{}).Append(nil)
		data = (&goAwayFrame{StreamID: 1}).Append(data)
		testClientConnGoAwayFailures(t, data, nil, ErrCodeIDError)
	})

	t.Run("increased stream ID", func(t *testing.T) {
		localConn, peerConn := newConnPair(t)

		cc := (&Transport{}).NewClientConn(localConn)

		// need an active stream so the connection doesn't close after the first GOAWAY
		_, err := cc.OpenRequestStream(context.Background())
		require.NoError(t, err)

		controlStr, err := peerConn.OpenUniStream()
		require.NoError(t, err)
		b := quicvarint.Append(nil, streamTypeControlStream)
		b = (&settingsFrame{}).Append(b)
		b = (&goAwayFrame{StreamID: 4}).Append(b)
		b = (&goAwayFrame{StreamID: 8}).Append(b)
		_, err = controlStr.Write(b)
		require.NoError(t, err)

		select {
		case <-peerConn.Context().Done():
			require.ErrorIs(t,
				context.Cause(peerConn.Context()),
				&quic.ApplicationError{Remote: true, ErrorCode: quic.ApplicationErrorCode(ErrCodeIDError)},
			)
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for close")
		}
	})
}

func testClientConnGoAwayFailures(t *testing.T, data []byte, readErr error, expectedErr ErrCode) {
	localConn, peerConn := newConnPair(t)

	(&Transport{}).NewClientConn(localConn)

	controlStr, err := peerConn.OpenUniStream()
	require.NoError(t, err)
	_, err = controlStr.Write(quicvarint.Append(nil, streamTypeControlStream))
	require.NoError(t, err)

	switch readErr {
	case nil:
		_, err = controlStr.Write(data)
		require.NoError(t, err)
	case io.EOF:
		_, err = controlStr.Write(data)
		require.NoError(t, err)
		require.NoError(t, controlStr.Close())
	default:
		// make sure the stream type is received
		time.Sleep(scaleDuration(10 * time.Millisecond))
		controlStr.CancelWrite(1337)
	}

	select {
	case <-peerConn.Context().Done():
		require.ErrorIs(t,
			context.Cause(peerConn.Context()),
			&quic.ApplicationError{Remote: true, ErrorCode: quic.ApplicationErrorCode(expectedErr)},
		)
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for close")
	}
}

func TestClientConnHandleBidirectionalStream(t *testing.T) {
	clientConn, serverConn := newConnPair(t)

	cc := (&Transport{}).NewClientConn(clientConn)

	str, err := clientConn.OpenStream()
	require.NoError(t, err)
	cc.HandleBidirectionalStream(str)

	select {
	case <-serverConn.Context().Done():
		require.ErrorIs(t,
			context.Cause(serverConn.Context()),
			&quic.ApplicationError{Remote: true, ErrorCode: quic.ApplicationErrorCode(ErrCodeStreamCreationError)},
		)
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for connection close")
	}
}

func TestRawClientConnHandleUnidirectionalStream(t *testing.T) {
	clientConn, serverConn := newConnPair(t)

	cc := (&Transport{}).NewRawClientConn(clientConn)

	b := quicvarint.Append(nil, streamTypeControlStream)
	b = (&settingsFrame{}).Append(b)
	str, err := serverConn.OpenUniStream()
	require.NoError(t, err)
	_, err = str.Write(b)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	uniStr, err := clientConn.AcceptUniStream(ctx)
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		cc.HandleUnidirectionalStream(uniStr)
	}()

	select {
	case <-cc.ReceivedSettings():
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for settings")
	}
	require.NotNil(t, cc.Settings())
}
