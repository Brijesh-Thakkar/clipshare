package crypto

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a controllable clock shared with a Cipher.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Unix(1_800_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func cipherWithClock(t *testing.T, clk *fakeClock, opts ...Option) *Cipher {
	t.Helper()
	opts = append([]Option{WithClock(clk.Now)}, opts...)
	c, err := NewCipherWithParams("pw", testParams, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestReplayedMessageIsRejected captures one valid message and delivers it
// twice, as a network attacker who recorded it would. The second delivery
// must be rejected; otherwise the attacker can overwrite a victim's
// clipboard with old content. (Written first, it failed against the
// pre-fix code with "VULNERABLE: replayed message was accepted".)
func TestReplayedMessageIsRejected(t *testing.T) {
	c := newTestCipher(t, "pw")

	captured, err := c.Encrypt([]byte("send-money-to-mallory"), testSender, testFormat)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := c.Decrypt(captured, testFormat); err != nil {
		t.Fatalf("first delivery must succeed: %v", err)
	}
	if _, _, err := c.Decrypt(captured, testFormat); !errors.Is(err, ErrReplay) {
		t.Fatalf("second delivery: got %v, want ErrReplay", err)
	}
}

func TestOldCaptureRejectedAsStaleAfterWindow(t *testing.T) {
	clk := newClock()
	sender := cipherWithClock(t, clk)
	receiver := cipherWithClock(t, clk)

	captured, _ := sender.Encrypt([]byte("old"), testSender, testFormat)
	clk.Advance(DefaultMaxSkew + time.Second)

	if _, _, err := receiver.Decrypt(captured, testFormat); !errors.Is(err, ErrStaleMessage) {
		t.Fatalf("got %v, want ErrStaleMessage", err)
	}
}

func TestClockSkewWithinWindowAccepted(t *testing.T) {
	sClk, rClk := newClock(), newClock()
	sender := cipherWithClock(t, sClk)
	receiver := cipherWithClock(t, rClk)

	for _, skew := range []time.Duration{30 * time.Second, -30 * time.Second} {
		rClk.t = sClk.t.Add(skew)
		msg, _ := sender.Encrypt([]byte("x"), testSender, testFormat)
		if _, _, err := receiver.Decrypt(msg, testFormat); err != nil {
			t.Fatalf("skew %s must be tolerated: %v", skew, err)
		}
	}
}

func TestExcessiveClockSkewRejectedInBothDirections(t *testing.T) {
	for _, skew := range []time.Duration{2 * time.Minute, -2 * time.Minute} {
		sClk, rClk := newClock(), newClock()
		sender := cipherWithClock(t, sClk)
		receiver := cipherWithClock(t, rClk)
		rClk.t = sClk.t.Add(skew)

		msg, _ := sender.Encrypt([]byte("x"), testSender, testFormat)
		if _, _, err := receiver.Decrypt(msg, testFormat); !errors.Is(err, ErrStaleMessage) {
			t.Fatalf("skew %s: got %v, want ErrStaleMessage", skew, err)
		}
	}
}

func TestOutOfOrderDeliveryAccepted(t *testing.T) {
	clk := newClock()
	sender := cipherWithClock(t, clk)
	receiver := cipherWithClock(t, clk)

	first, _ := sender.Encrypt([]byte("1"), testSender, testFormat)
	clk.Advance(time.Second)
	second, _ := sender.Encrypt([]byte("2"), testSender, testFormat)

	// No sequence counters, so delivery order does not matter.
	for _, m := range [][]byte{second, first} {
		if _, _, err := receiver.Decrypt(m, testFormat); err != nil {
			t.Fatalf("out-of-order delivery rejected: %v", err)
		}
	}
}

func TestSenderRestartNeedsNoCounterReset(t *testing.T) {
	clk := newClock()
	receiver := cipherWithClock(t, clk)

	before := cipherWithClock(t, clk)
	m1, _ := before.Encrypt([]byte("a"), testSender, testFormat)
	if _, _, err := receiver.Decrypt(m1, testFormat); err != nil {
		t.Fatal(err)
	}

	// "Restart" the sender: a brand-new Cipher instance, same sender id.
	clk.Advance(time.Second)
	after := cipherWithClock(t, clk)
	m2, _ := after.Encrypt([]byte("b"), testSender, testFormat)
	if _, _, err := receiver.Decrypt(m2, testFormat); err != nil {
		t.Fatalf("message after sender restart rejected: %v", err)
	}
}

func TestTamperedTimestampFailsAuthentication(t *testing.T) {
	clk := newClock()
	sender := cipherWithClock(t, clk)
	receiver := cipherWithClock(t, clk)

	msg, _ := sender.Encrypt([]byte("x"), testSender, testFormat)
	// An attacker "refreshes" an old capture by rewriting its timestamp.
	msg[offNonce-1] ^= 0x01 // last byte of the timestamp

	if _, _, err := receiver.Decrypt(msg, testFormat); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("timestamp tampering: got %v, want authentication failure", err)
	}
}

func TestReplayCacheExpiresAndStaysBounded(t *testing.T) {
	clk := newClock()
	sender := cipherWithClock(t, clk)
	receiver := cipherWithClock(t, clk)

	for i := 0; i < 50; i++ {
		m, _ := sender.Encrypt([]byte("x"), testSender, testFormat)
		if _, _, err := receiver.Decrypt(m, testFormat); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(receiver.replay.seen); n != 50 {
		t.Fatalf("cache = %d, want 50", n)
	}

	clk.Advance(2*DefaultMaxSkew + time.Second)
	m, _ := sender.Encrypt([]byte("x"), testSender, testFormat)
	if _, _, err := receiver.Decrypt(m, testFormat); err != nil {
		t.Fatal(err)
	}
	if n := len(receiver.replay.seen); n != 1 {
		t.Fatalf("expired entries not purged: cache = %d, want 1", n)
	}
}

func TestReplayCacheFullFailsClosed(t *testing.T) {
	clk := newClock()
	sender := cipherWithClock(t, clk)
	receiver := cipherWithClock(t, clk, WithReplayCacheSize(3))

	for i := 0; i < 3; i++ {
		m, _ := sender.Encrypt([]byte("x"), testSender, testFormat)
		if _, _, err := receiver.Decrypt(m, testFormat); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := sender.Encrypt([]byte("x"), testSender, testFormat)
	if _, _, err := receiver.Decrypt(m, testFormat); !errors.Is(err, ErrReplayCacheFull) {
		t.Fatalf("got %v, want ErrReplayCacheFull", err)
	}
}

func TestConcurrentDuplicateDeliveryAcceptedExactlyOnce(t *testing.T) {
	clk := newClock()
	sender := cipherWithClock(t, clk)
	receiver := cipherWithClock(t, clk)
	msg, _ := sender.Encrypt([]byte("x"), testSender, testFormat)

	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := receiver.Decrypt(msg, testFormat); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("accepted %d times, want exactly 1", ok.Load())
	}
}

// TestKnownLimitationReceiverRestartReopensWindow documents (and pins) an
// accepted limitation: the seen-message cache lives in memory, so after the
// RECEIVER restarts, a capture that is still inside the timestamp window can
// be replayed once. The window is DefaultMaxSkew (60 s).
func TestKnownLimitationReceiverRestartReopensWindow(t *testing.T) {
	clk := newClock()
	sender := cipherWithClock(t, clk)
	receiver := cipherWithClock(t, clk)

	msg, _ := sender.Encrypt([]byte("x"), testSender, testFormat)
	if _, _, err := receiver.Decrypt(msg, testFormat); err != nil {
		t.Fatal(err)
	}

	restarted := cipherWithClock(t, clk)
	if _, _, err := restarted.Decrypt(msg, testFormat); err != nil {
		t.Fatalf("limitation changed (good news?) - update docs: %v", err)
	}

	// ...but once the window has passed, the capture is dead.
	clk.Advance(DefaultMaxSkew + time.Second)
	fresh := cipherWithClock(t, clk)
	if _, _, err := fresh.Decrypt(msg, testFormat); !errors.Is(err, ErrStaleMessage) {
		t.Fatalf("got %v, want ErrStaleMessage", err)
	}
}
