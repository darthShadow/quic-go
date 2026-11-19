package http3

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3/qlog"
	"github.com/quic-go/quic-go/qlogwriter"
	"github.com/quic-go/quic-go/testutils/events"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func getDataFrame(data []byte) []byte {
	b := (&dataFrame{Length: uint64(len(data))}).Append(nil)
	return append(b, data...)
}

func TestStreamReadDataFrames(t *testing.T) {
	var buf bytes.Buffer
	mockCtrl := gomock.NewController(t)
	qstr := NewMockDatagramStream(mockCtrl)
	qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	qstr.EXPECT().Write(gomock.Any()).DoAndReturn(buf.Write).AnyTimes()
	qstr.EXPECT().Read(gomock.Any()).DoAndReturn(buf.Read).AnyTimes()

	var eventRecorder events.Recorder
	clientConn, _ := newConnPair(t, withClientRecorder(&eventRecorder))
	str := newStream(
		qstr,
		newRawConn(clientConn, false, 0, nil, nopControlStrHandler, &eventRecorder, nil),
		nil,
		&eventRecorder,
	)
	require.Same(t, clientConn.QlogTrace(), str.QlogTrace())

	buf.Write(getDataFrame([]byte("foobar")))
	b := make([]byte, 3)
	n, err := str.Read(b)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.Equal(t, []byte("foo"), b)
	n, err = str.Read(b)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.Equal(t, []byte("bar"), b)

	expectedLen, _ := expectedFrameLength(t, &dataFrame{Length: 6})
	require.Equal(t,
		[]qlogwriter.Event{
			qlog.FrameParsed{
				StreamID: 42,
				Raw:      qlog.RawInfo{Length: expectedLen, PayloadLength: 6},
				Frame:    qlog.Frame{Frame: qlog.DataFrame{}},
			},
		},
		eventRecorder.Events(qlog.FrameParsed{}),
	)
	eventRecorder.Clear()

	buf.Write(getDataFrame([]byte("baz")))
	b = make([]byte, 10)
	n, err = str.Read(b)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.Equal(t, []byte("baz"), b[:n])
	require.Len(t, eventRecorder.Events(qlog.FrameParsed{}), 1)
	eventRecorder.Clear()

	buf.Write(getDataFrame([]byte("lorem")))
	buf.Write(getDataFrame(nil))
	buf.Write(getDataFrame([]byte("ipsum")))

	data, err := io.ReadAll(str)
	require.NoError(t, err)
	require.Equal(t, "loremipsum", string(data))
	require.Len(t, eventRecorder.Events(qlog.FrameParsed{}), 3)
	eventRecorder.Clear()

	// invalid frame
	buf.Write([]byte("invalid"))
	_, err = str.Read([]byte{0})
	require.Error(t, err)
}

func TestStreamInvalidFrame(t *testing.T) {
	var b bytes.Buffer
	_, err := writeTrailers(&b, http.Header{"Foo": {"bar"}}, 42, nil)
	require.NoError(t, err)
	trailers := b.Bytes()
	for _, tc := range []struct {
		name string
		data []byte
		err  string
		code ErrCode
	}{
		{
			name: "unexpected frame",
			data: (&settingsFrame{}).Append(nil),
			err:  "peer sent an unexpected frame",
			code: ErrCodeFrameUnexpected,
		},
		{
			name: "DATA after trailers",
			data: slices.Concat(trailers, getDataFrame([]byte("foo"))),
			err:  "DATA frame received after trailers",
			code: ErrCodeFrameUnexpected,
		},
		{
			name: "HEADERS after trailers",
			data: slices.Concat(trailers, trailers),
			err:  "additional HEADERS frame received after trailers",
			code: ErrCodeFrameUnexpected,
		},
		{
			name: "truncated DATA",
			data: getDataFrame([]byte("foobar"))[:5],
			err:  "unexpected EOF",
			code: ErrCodeFrameError,
		},
		{
			name: "truncated trailers",
			data: (&headersFrame{Length: 3}).Append(nil),
			err:  "unexpected EOF",
			code: ErrCodeFrameError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := bytes.NewBuffer(tc.data)
			mockCtrl := gomock.NewController(t)
			qstr := NewMockDatagramStream(mockCtrl)
			qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
			qstr.EXPECT().Write(gomock.Any()).DoAndReturn(buf.Write).AnyTimes()
			qstr.EXPECT().Read(gomock.Any()).DoAndReturn(buf.Read).AnyTimes()
			clientConn, serverConn := newConnPair(t)

			str := newStream(
				qstr,
				newRawConn(clientConn, false, math.MaxInt, nil, nopControlStrHandler, nil, nil),
				nil,
				nil,
			)

			_, err := io.ReadAll(str)
			require.ErrorContains(t, err, tc.err)

			select {
			case <-serverConn.Context().Done():
				var appErr *quic.ApplicationError
				require.ErrorAs(t, context.Cause(serverConn.Context()), &appErr)
				require.Equal(t, quic.ApplicationErrorCode(tc.code), appErr.ErrorCode)
			case <-time.After(time.Second):
				t.Fatal("timeout")
			}
		})
	}
}

func TestStreamWrite(t *testing.T) {
	var buf bytes.Buffer
	mockCtrl := gomock.NewController(t)
	qstr := NewMockDatagramStream(mockCtrl)
	qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	qstr.EXPECT().Write(gomock.Any()).DoAndReturn(buf.Write).AnyTimes()
	var eventRecorder events.Recorder
	clientConn, _ := newConnPair(t)
	str := newStream(qstr, newRawConn(clientConn, false, 0, nil, nopControlStrHandler, &eventRecorder, nil), nil, &eventRecorder)
	str.Write([]byte("foo"))
	str.Write([]byte("foobar"))

	fp := frameParser{r: &buf}
	f, err := fp.ParseNext(nil)
	require.NoError(t, err)
	f1Len, f1PayloadLen := expectedFrameLength(t, &dataFrame{Length: 3})
	require.Equal(t, &dataFrame{Length: 3}, f)
	b := make([]byte, 3)
	_, err = io.ReadFull(&buf, b)
	require.NoError(t, err)
	require.Equal(t, []byte("foo"), b)

	fp = frameParser{r: &buf}
	f, err = fp.ParseNext(nil)
	require.NoError(t, err)
	f2Len, f2PayloadLen := expectedFrameLength(t, &dataFrame{Length: 6})
	require.Equal(t, &dataFrame{Length: 6}, f)
	b = make([]byte, 6)
	_, err = io.ReadFull(&buf, b)
	require.NoError(t, err)
	require.Equal(t, []byte("foobar"), b)

	require.Equal(t,
		[]qlogwriter.Event{
			qlog.FrameCreated{
				StreamID: 42,
				Raw:      qlog.RawInfo{Length: f1Len, PayloadLength: f1PayloadLen},
				Frame:    qlog.Frame{Frame: qlog.DataFrame{}},
			},
			qlog.FrameCreated{
				StreamID: 42,
				Raw:      qlog.RawInfo{Length: f2Len, PayloadLength: f2PayloadLen},
				Frame:    qlog.Frame{Frame: qlog.DataFrame{}},
			},
		},
		eventRecorder.Events(qlog.FrameCreated{}),
	)
}

// The DATA frame header must not leave in a Write of its own: it would ride in a packet of its own.
func TestStreamWriteHeaderWithPayload(t *testing.T) {
	data := make([]byte, 32<<10)
	for i := range data {
		data[i] = byte(i)
	}
	mockCtrl := gomock.NewController(t)
	qstr := NewMockDatagramStream(mockCtrl)
	qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	var writes [][]byte
	qstr.EXPECT().Write(gomock.Any()).DoAndReturn(func(b []byte) (int, error) {
		writes = append(writes, bytes.Clone(b))
		return len(b), nil
	}).AnyTimes()
	str := newStream(qstr, nil, nil, nil)

	// a write of 32 KiB: the first Write carries the header and as much payload as fills a 1452-byte packet, the second the rest
	n, err := str.Write(data)
	require.NoError(t, err)
	require.Equal(t, len(data), n)
	require.Len(t, writes, 2)
	require.Len(t, writes[0], 1452)
	require.Equal(t, getDataFrame(data), bytes.Join(writes, nil))

	// a short write is one Write, and the buffer of the first one is reused without leaking its bytes
	writes = nil
	n, err = str.Write(data[:100])
	require.NoError(t, err)
	require.Equal(t, 100, n)
	require.Len(t, writes, 1)
	require.Equal(t, getDataFrame(data[:100]), writes[0])
}

// ReadFrom writes each chunk as one DATA frame of up to 128 KiB, also when the caller passes an *os.File directly:
// its WriteTo would copy in 32 KiB chunks.
func TestStreamReadFromFile(t *testing.T) {
	data := make([]byte, 300<<10)
	for i := range data {
		data[i] = byte(i * 7)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "data"))
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	_, err = f.Write(data)
	require.NoError(t, err)
	_, err = f.Seek(0, io.SeekStart)
	require.NoError(t, err)

	var buf bytes.Buffer
	mockCtrl := gomock.NewController(t)
	qstr := NewMockDatagramStream(mockCtrl)
	qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	qstr.EXPECT().Write(gomock.Any()).DoAndReturn(buf.Write).AnyTimes()
	str := newStream(qstr, nil, nil, nil)

	n, err := str.ReadFrom(f)
	require.NoError(t, err)
	require.Equal(t, int64(len(data)), n)

	var got []byte
	var longest uint64
	fp := frameParser{r: &buf}
	for {
		frame, err := fp.ParseNext(nil)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		df, ok := frame.(*dataFrame)
		require.True(t, ok, "unexpected frame %T", frame)
		require.LessOrEqual(t, df.Length, uint64(128<<10))
		longest = max(longest, df.Length)
		payload := make([]byte, df.Length)
		_, err = io.ReadFull(&buf, payload)
		require.NoError(t, err)
		got = append(got, payload...)
	}
	require.Equal(t, data, got)
	require.Greater(t, longest, uint64(32<<10))
}

// blockingReader returns its data, then blocks until release is closed, then returns io.EOF.
type blockingReader struct {
	data    []byte
	release chan struct{}
}

func (r *blockingReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	<-r.release
	return 0, io.EOF
}

// ReadFrom writes what a Read returns without waiting for more bytes.
func TestStreamReadFromDoesNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		mockCtrl := gomock.NewController(t)
		qstr := NewMockDatagramStream(mockCtrl)
		qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
		qstr.EXPECT().Write(gomock.Any()).DoAndReturn(buf.Write).AnyTimes()
		str := newStream(qstr, nil, nil, nil)

		src := &blockingReader{data: []byte("foobar"), release: make(chan struct{})}
		done := make(chan error, 1)
		go func() {
			_, err := str.ReadFrom(src)
			done <- err
		}()

		// the source is blocked in its second Read: the first 6 bytes must be on the stream
		synctest.Wait()
		require.Equal(t, getDataFrame([]byte("foobar")), buf.Bytes())

		close(src.release)
		require.NoError(t, <-done)
	})
}

// A payload of more than one packet goes out in two Writes: the header with the first 1452 - len(header) bytes, then the rest.
// When the second one fails partway, the first one's bytes count in the returned length, and a retry completes the frame.
func TestStreamWritePartialErrorOnSecondWrite(t *testing.T) {
	data := make([]byte, 3000)
	for i := range data {
		data[i] = byte(i)
	}
	const accepted = 100 // bytes of the second Write that go out before the deadline expires
	headerLen := len(getDataFrame(data)) - len(data)
	inFirstWrite := firstWriteSize - headerLen

	var buf bytes.Buffer
	var sizes []int
	deadlineExpired := true
	mockCtrl := gomock.NewController(t)
	qstr := NewMockDatagramStream(mockCtrl)
	qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	qstr.EXPECT().Write(gomock.Any()).DoAndReturn(func(b []byte) (int, error) {
		sizes = append(sizes, len(b))
		if deadlineExpired && len(sizes) == 2 {
			n, _ := buf.Write(b[:accepted])
			return n, os.ErrDeadlineExceeded
		}
		return buf.Write(b)
	}).AnyTimes()
	str := newStream(qstr, nil, nil, nil)

	n, err := str.Write(data)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Equal(t, []int{firstWriteSize, len(data) - inFirstWrite}, sizes)
	require.Equal(t, inFirstWrite+accepted, n)

	// retry, as an application would after extending the write deadline:
	// the unfinished DATA frame is completed, and a new one is started for the rest
	deadlineExpired = false
	rest := slices.Concat(data[n:], []byte("baz"))
	m, err := str.Write(rest)
	require.NoError(t, err)
	require.Equal(t, len(rest), m)
	require.Equal(t, append(getDataFrame(data), getDataFrame([]byte("baz"))...), buf.Bytes())
}

func TestStreamWriteRetry(t *testing.T) {
	data := []byte("foobar")
	for cut := range len(getDataFrame(data)) {
		t.Run(fmt.Sprintf("deadline after %d bytes", cut), func(t *testing.T) {
			var buf bytes.Buffer
			deadlineExpired := true
			mockCtrl := gomock.NewController(t)
			qstr := NewMockDatagramStream(mockCtrl)
			qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
			qstr.EXPECT().Write(gomock.Any()).DoAndReturn(func(b []byte) (int, error) {
				if deadlineExpired && buf.Len()+len(b) > cut {
					n, _ := buf.Write(b[:cut-buf.Len()])
					return n, os.ErrDeadlineExceeded
				}
				return buf.Write(b)
			}).AnyTimes()
			str := newStream(qstr, nil, nil, nil)

			n, err := str.Write(data)
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			// retry after extending the write deadline:
			// the unfinished DATA frame is completed, and a new one is started for the rest
			deadlineExpired = false
			_, err = str.Write(slices.Concat(data[n:], []byte("baz")))
			require.NoError(t, err)
			expected := append(getDataFrame(data), getDataFrame([]byte("baz"))...)
			if cut == 0 { // nothing was written, so the retry is sent in a single DATA frame
				expected = getDataFrame([]byte("foobarbaz"))
			}
			require.Equal(t, expected, buf.Bytes())
		})
	}
}

func TestStreamTryWriteAllAfterPartialWrite(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	qstr := NewMockDatagramStream(mockCtrl)
	qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	// the header and the payload leave in one Write, which fails after the 2-byte header and 2 bytes of payload
	qstr.EXPECT().Write(getDataFrame([]byte("foobar"))).Return(4, os.ErrDeadlineExceeded)
	str := newStream(qstr, nil, nil, nil)
	_, err := str.Write([]byte("foobar"))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)

	// the unfinished DATA frame is completed, and a new one is started for the rest
	data := append([]byte("obar"), getDataFrame([]byte("baz"))...)
	qstr.EXPECT().TryWriteAll(data).Return(quic.ErrWouldBlock)
	require.ErrorIs(t, str.TryWriteAll([]byte("obarbaz")), quic.ErrWouldBlock)
	// nothing was queued, so the next call sends the same data
	qstr.EXPECT().TryWriteAll(data).Return(nil)
	require.NoError(t, str.TryWriteAll([]byte("obarbaz")))
}

func TestStreamCloseAfterPartialWrite(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	qstr := NewMockDatagramStream(mockCtrl)
	qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	qstr.EXPECT().Write(getDataFrame([]byte("foobar"))).Return(4, os.ErrDeadlineExceeded)
	str := newStream(qstr, nil, nil, nil)
	_, err := str.Write([]byte("foobar"))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)

	// a FIN would truncate the DATA frame
	qstr.EXPECT().CancelWrite(quic.StreamErrorCode(ErrCodeRequestCanceled))
	require.Error(t, str.Close())
}

func TestStreamCloseAfterFailedWrite(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	qstr := NewMockDatagramStream(mockCtrl)
	qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	qstr.EXPECT().Write(gomock.Any()).Return(0, os.ErrDeadlineExceeded)
	str := newStream(qstr, nil, nil, nil)
	_, err := str.Write([]byte("foobar"))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)

	// nothing of the DATA frame was written
	qstr.EXPECT().Close()
	require.NoError(t, str.Close())
}

func TestStreamQlogWriteAfterConnectionClose(t *testing.T) {
	clientConn, _ := newConnPair(t)
	rec := &closeTrackingRecorder{closed: make(chan struct{})}
	conn := newRawConn(clientConn, false, 0, nil, nopControlStrHandler, rec, nil)
	qstr, err := clientConn.OpenStream()
	require.NoError(t, err)
	str := newStream(conn.TrackStream(qstr), conn, nil, rec)

	clientConn.CloseWithError(0, "")
	select {
	case <-rec.closed:
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
	// closeTrackingRecorder panics if an event is recorded after Close
	_, err = str.Write([]byte("foo"))
	require.Error(t, err)
}

func TestStreamTryWriteAll(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	qstr := NewMockDatagramStream(mockCtrl)
	qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	qstr.EXPECT().TryWriteAll(getDataFrame([]byte("foobar"))).Return(nil)
	qstr.EXPECT().TryWriteAll(getDataFrame([]byte("blocked"))).Return(quic.ErrWouldBlock)

	var eventRecorder events.Recorder
	clientConn, _ := newConnPair(t)
	str := newStream(qstr, newRawConn(clientConn, false, 0, nil, nopControlStrHandler, &eventRecorder, nil), nil, &eventRecorder)
	require.NoError(t, str.TryWriteAll([]byte("foobar")))
	require.ErrorIs(t, str.TryWriteAll([]byte("blocked")), quic.ErrWouldBlock)

	frameLen, payloadLen := expectedFrameLength(t, &dataFrame{Length: 6})
	require.Equal(t,
		[]qlogwriter.Event{
			qlog.FrameCreated{
				StreamID: 42,
				Raw:      qlog.RawInfo{Length: frameLen, PayloadLength: payloadLen},
				Frame:    qlog.Frame{Frame: qlog.DataFrame{}},
			},
		},
		eventRecorder.Events(qlog.FrameCreated{}),
	)
}

func TestRequestStream(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	qstr := NewMockDatagramStream(mockCtrl)
	qstr.EXPECT().StreamID().Return(quic.StreamID(42)).AnyTimes()
	requestWriter := newRequestWriter()
	clientConn, _ := newConnPair(t)
	conn := newRawConn(clientConn, false, math.MaxInt, nil, nopControlStrHandler, nil, nil)
	str := newRequestStream(
		newStream(
			qstr,
			conn,
			&httptrace.ClientTrace{},
			nil,
		),
		conn,
		requestWriter,
		make(chan struct{}),
		true,
	)
	require.Same(t, clientConn.QlogTrace(), str.QlogTrace())

	_, err := str.Read([]byte{0})
	require.EqualError(t, err, "http3: invalid use of RequestStream.Read before ReadResponse")
	_, err = str.Write([]byte{0})
	require.EqualError(t, err, "http3: invalid use of RequestStream.Write before SendRequestHeader")
	require.EqualError(t,
		str.TryWriteAll([]byte{0}),
		"http3: invalid use of RequestStream.TryWriteAll before SendRequestHeader",
	)

	// calling ReadResponse before SendRequestHeader is not valid
	_, err = str.ReadResponse()
	require.EqualError(t, err, "http3: invalid use of RequestStream.ReadResponse before SendRequestHeader")
	// SendRequestHeader can't be used for requests that have a request body
	require.EqualError(t,
		str.SendRequestHeader(
			httptest.NewRequest(http.MethodGet, "https://quic-go.net", strings.NewReader("foobar")),
		),
		"http3: invalid use of RequestStream.SendRequestHeader with a request that has a request body",
	)
	// Extended CONNECT requests wait for the server's SETTINGS, unless the stream is canceled
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(&quic.StreamError{StreamID: 42, ErrorCode: 1337})
	qstr.EXPECT().Context().Return(ctx)
	connectReq := httptest.NewRequest(http.MethodConnect, "https://quic-go.net", nil)
	connectReq.Proto = "connect"
	require.ErrorIs(t, str.SendRequestHeader(connectReq), &Error{ErrorCode: 1337})

	req := httptest.NewRequest(http.MethodGet, "https://quic-go.net", nil)
	qstr.EXPECT().Write(gomock.Any()).AnyTimes()
	require.NoError(t, str.SendRequestHeader(req))
	// duplicate calls are not allowed
	require.EqualError(t, str.SendRequestHeader(req), "http3: invalid duplicate use of RequestStream.SendRequestHeader")
	qstr.EXPECT().TryWriteAll(getDataFrame([]byte("request body"))).Return(nil)
	require.NoError(t, str.TryWriteAll([]byte("request body")))

	buf := bytes.NewBuffer(encodeResponse(t, http.StatusOK))
	buf.Write((&dataFrame{Length: 6}).Append(nil))
	buf.Write([]byte("foobar"))
	qstr.EXPECT().Read(gomock.Any()).DoAndReturn(buf.Read).AnyTimes()
	rsp, err := str.ReadResponse()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rsp.StatusCode)

	b := make([]byte, 10)
	n, err := str.Read(b)
	require.NoError(t, err)
	require.Equal(t, 6, n)
	require.Equal(t, []byte("foobar"), b[:n])
}
