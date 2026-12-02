package model

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"
)

// Attempt describes a decision by the shared resilience policy. Runtime
// adapters can persist this through an observer without coupling model code to
// a particular transport or transcript implementation.
type Attempt struct {
	Provider, Model string
	Number          int
	Fallback        bool
	Remaining       time.Duration
	Outcome         string // requested, failed, retrying, fallback, circuit_open, budget_exhausted, output_committed, completed
	Error           error
}

type attemptObserverKey struct{}

func WithAttemptObserver(ctx context.Context, observe func(Attempt)) context.Context {
	return context.WithValue(ctx, attemptObserverKey{}, observe)
}

func observeAttempt(ctx context.Context, attempt Attempt) {
	if observe, ok := ctx.Value(attemptObserverKey{}).(func(Attempt)); ok && observe != nil {
		observe(attempt)
	}
}

// CircuitBreakers coordinates provider/model circuit state across multiple
// ResilientClient instances (such as primary, explore, and compactor clients).
type CircuitBreakers struct {
	mu       sync.Mutex
	breakers map[string]breaker
}

func NewCircuitBreakers() *CircuitBreakers {
	return &CircuitBreakers{breakers: make(map[string]breaker)}
}

// ResilientClient is the shared policy boundary for model retries, failover,
// and provider/model circuit breaking. Only typed transient, rate-limited, and
// unavailable provider failures may be retried or sent to a fallback.
type ResilientClient struct {
	Primary, Fallback                                               Client
	PrimaryProvider, FallbackProvider                               string
	FallbackModel                                                   string
	MaxAttempts, FailureThreshold                                   int
	Cooldown, RetryDelay, MinAttemptBudget, MinInitialAttemptBudget time.Duration
	Now                                                             func() time.Time
	Sleep                                                           func(context.Context, time.Duration) error
	Breakers                                                        *CircuitBreakers

	mu       sync.Mutex
	breakers map[string]breaker
}

type breaker struct {
	failures  int
	openUntil time.Time
}

func (c *ResilientClient) Generate(ctx context.Context, request Request, sink EventSink) (Response, error) {
	if c == nil || c.Primary == nil {
		return Response{}, &Error{Kind: ErrorUnavailable, Message: "primary model provider is not configured"}
	}
	stream := newCommittedStream(sink)
	response, err := c.generate(ctx, c.Primary, c.primaryProvider(), request, stream.publish, stream, false)
	if err == nil {
		return response, nil
	}
	if stream.hasCommitted() || !canFailover(err) || c.Fallback == nil || c.FallbackModel == "" {
		return Response{}, err
	}
	observeAttempt(ctx, c.attempt(ctx, c.fallbackProvider(), c.FallbackModel, 1, true, "fallback", err))
	fallback := request
	fallback.Model = c.FallbackModel
	response, fallbackErr := c.generate(ctx, c.Fallback, c.fallbackProvider(), fallback, stream.publish, stream, true)
	if fallbackErr == nil {
		return response, nil
	}
	if canFailover(fallbackErr) {
		return Response{}, &Error{Kind: ErrorFallbackExhausted, Message: "model fallback chain exhausted", Cause: fallbackErr}
	}
	return Response{}, fallbackErr
}

func (c *ResilientClient) generate(ctx context.Context, client Client, provider string, request Request, sink EventSink, stream *committedStream, fallback bool) (Response, error) {
	key := provider + "/" + request.Model
	if err := c.allow(key); err != nil {
		observeAttempt(ctx, c.attempt(ctx, provider, request.Model, 0, fallback, "circuit_open", err))
		return Response{}, err
	}
	var last error
	for number := 1; number <= c.maxAttempts(); number++ {
		minimum := c.minBudget()
		if number == 1 {
			minimum = c.minInitialBudget()
		}
		if err := c.requireBudget(ctx, 0, minimum); err != nil {
			observeAttempt(ctx, c.attempt(ctx, provider, request.Model, number, fallback, "budget_exhausted", err))
			return Response{}, err
		}
		observeAttempt(ctx, c.attempt(ctx, provider, request.Model, number, fallback, "requested", nil))
		attemptCtx := context.WithValue(ctx, attemptIdentityKey{}, attemptIdentity{provider, number, fallback})
		response, err := DispatchAttempt(attemptCtx, client, request, sink)
		if err == nil {
			c.succeed(key)
			observeAttempt(ctx, c.attempt(ctx, provider, request.Model, number, fallback, "completed", nil))
			return response, nil
		}
		last = err
		if !retryable(err) {
			observeAttempt(ctx, c.attempt(ctx, provider, request.Model, number, fallback, "failed", err))
			return Response{}, err
		}
		c.fail(key)
		if stream.hasCommitted() {
			committed := &Error{
				Kind:    ErrorOutputCommitted,
				Message: "model stream failed after output was committed; retry is unsafe",
				Cause:   err,
			}
			observeAttempt(ctx, c.attempt(ctx, provider, request.Model, number, fallback, "output_committed", committed))
			return Response{}, committed
		}
		observeAttempt(ctx, c.attempt(ctx, provider, request.Model, number, fallback, "failed", err))
		if number == c.maxAttempts() {
			break
		}
		delay := c.retryDelay(number)
		if err := c.requireBudget(ctx, delay, c.minBudget()); err != nil {
			observeAttempt(ctx, c.attempt(ctx, provider, request.Model, number, fallback, "budget_exhausted", err))
			return Response{}, err
		}
		observeAttempt(ctx, c.attempt(ctx, provider, request.Model, number, fallback, "retrying", err))
		if err := c.sleep(ctx, delay); err != nil {
			return Response{}, err
		}
	}
	return Response{}, last
}

func (c *ResilientClient) maxAttempts() int {
	if c.MaxAttempts > 0 {
		return c.MaxAttempts
	}
	return 3
}
func (c *ResilientClient) primaryProvider() string {
	if c.PrimaryProvider != "" {
		return c.PrimaryProvider
	}
	return "primary"
}
func (c *ResilientClient) fallbackProvider() string {
	if c.FallbackProvider != "" {
		return c.FallbackProvider
	}
	return "fallback"
}
func (c *ResilientClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}
func (c *ResilientClient) retryDelay(attempt int) time.Duration {
	const maximum = 30 * time.Second
	delay := c.RetryDelay
	if delay <= 0 {
		delay = 500 * time.Millisecond
	}
	// Saturate before doubling to avoid overflow, even for extreme settings.
	delay = min(delay, maximum)
	for n := 1; n < attempt && delay < maximum; n++ {
		delay = min(delay, maximum/2) * 2
	}
	// Equal jitter keeps half the backoff and randomizes the rest, spreading
	// concurrent retries without collapsing the exponential delay to zero.
	half := (delay + 1) / 2
	return half + time.Duration(rand.Int64N(int64(delay-half)+1))
}
func (c *ResilientClient) minBudget() time.Duration {
	if c.MinAttemptBudget > 0 {
		return c.MinAttemptBudget
	}
	return 45 * time.Second
}
func (c *ResilientClient) minInitialBudget() time.Duration {
	if c.MinInitialAttemptBudget > 0 {
		return c.MinInitialAttemptBudget
	}
	if c.MinAttemptBudget > 0 {
		return c.MinAttemptBudget
	}
	return 10 * time.Second
}
func (c *ResilientClient) threshold() int {
	if c.FailureThreshold > 0 {
		return c.FailureThreshold
	}
	return 3
}
func (c *ResilientClient) cooldown() time.Duration {
	if c.Cooldown > 0 {
		return c.Cooldown
	}
	return 30 * time.Second
}
func (c *ResilientClient) attempt(ctx context.Context, provider, name string, number int, fallback bool, outcome string, err error) Attempt {
	remaining := time.Duration(0)
	if deadline, ok := ctx.Deadline(); ok {
		remaining = deadline.Sub(c.now())
	}
	return Attempt{Provider: provider, Model: name, Number: number, Fallback: fallback, Outcome: outcome, Error: err, Remaining: remaining}
}
func (c *ResilientClient) requireBudget(ctx context.Context, delay, minimum time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil
	}
	if deadline.Sub(c.now()) >= minimum+delay {
		return nil
	}
	return &Error{Kind: ErrorBudgetExhausted, Message: "turn execution budget is insufficient for another model request"}
}
func (c *ResilientClient) lockBreakers() (*sync.Mutex, map[string]breaker) {
	if c.Breakers != nil {
		c.Breakers.mu.Lock()
		if c.Breakers.breakers == nil {
			c.Breakers.breakers = make(map[string]breaker)
		}
		return &c.Breakers.mu, c.Breakers.breakers
	}
	c.mu.Lock()
	if c.breakers == nil {
		c.breakers = make(map[string]breaker)
	}
	return &c.mu, c.breakers
}

func (c *ResilientClient) allow(key string) error {
	mu, breakers := c.lockBreakers()
	defer mu.Unlock()
	state := breakers[key]
	if state.openUntil.After(c.now()) {
		return &Error{Kind: ErrorCircuitOpen, Message: "model provider circuit is open"}
	}
	if !state.openUntil.IsZero() {
		delete(breakers, key)
	}
	return nil
}
func (c *ResilientClient) succeed(key string) {
	mu, breakers := c.lockBreakers()
	defer mu.Unlock()
	delete(breakers, key)
}
func (c *ResilientClient) fail(key string) {
	mu, breakers := c.lockBreakers()
	defer mu.Unlock()
	state := breakers[key]
	state.failures++
	if state.failures >= c.threshold() {
		state.openUntil = c.now().Add(c.cooldown())
	}
	breakers[key] = state
}
func (c *ResilientClient) sleep(ctx context.Context, delay time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
func retryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var typed *Error
	return errors.As(err, &typed) && typed.Retryable && (typed.Kind == ErrorTransient || typed.Kind == ErrorRateLimited || typed.Kind == ErrorUnavailable || typed.Kind == ErrorProtocol)
}

// An open primary circuit skips that provider, not the healthy fallback.
// This deliberately differs from retryable: retrying an open circuit is futile.
func canFailover(err error) bool {
	return retryable(err) || ErrorKindOf(err) == ErrorCircuitOpen
}

// committedStream tracks events that cross the point at which retrying a
// request can replay user-visible output. Transport lifecycle, usage, and
// completed tool-call events are intentionally excluded: the runtime does not
// execute a tool until it has received the final response, and product
// surfaces do not render those stream events as assistant text.
type committedStream struct {
	mu        sync.Mutex
	sink      EventSink
	committed bool
}

func newCommittedStream(sink EventSink) *committedStream { return &committedStream{sink: sink} }

func (s *committedStream) publish(event StreamEvent) error {
	// Once handed to the consumer, output may be visible even if its receipt fails.
	// Mark that boundary before invoking code whose effects we cannot roll back.
	if commitsOutput(event) {
		s.mu.Lock()
		s.committed = true
		s.mu.Unlock()
	}
	if s.sink != nil {
		return s.sink(event)
	}
	return nil
}

func (s *committedStream) hasCommitted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committed
}

func commitsOutput(event StreamEvent) bool {
	return event.Type == StreamTextDelta && event.Text != ""
}

func (*ResilientClient) ManagesModelAttempts() bool { return true }
