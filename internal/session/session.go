// Package session coordinates the turns, replies and playback of one browser
// session. docs/contracts.md describes the messages and their ordering.
package session

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"colloquy/internal/protocol"
	"colloquy/internal/provider"
)

const (
	// maximumUnplayedSegments bounds how far synthesis runs ahead of playback:
	// one segment being heard and one ready to follow it.
	maximumUnplayedSegments = 2
	// maximumQueuedPhrases bounds the text waiting to be spoken. It is several
	// minutes of speech; a reply beyond that is better read than heard.
	maximumQueuedPhrases = 32
	// microphoneQueueChunks is several seconds of audio. A recognizer that falls
	// further behind than this is treated as failed, because dropping samples
	// would silently corrupt the transcript and blocking would stop keepalives.
	microphoneQueueChunks = 256

	replyFailureMessage = "The reply failed. Your message may or may not have been acted on, and it was not sent again."
)

type timing struct {
	// quietGrace is how long recognized words may trail the end of detected
	// speech before it counts as a false alarm.
	quietGrace time.Duration
	// speechLimit answers a detection that never goes quiet and yields no words.
	speechLimit time.Duration
	// replyPause is how long the reply may stall before a sentence at the end of
	// the buffer is spoken, for example while the agent runs a tool.
	replyPause time.Duration
	// turnGrace is how long finalized speech waits for the user to resume before
	// it is submitted. Zero disables the wait.
	turnGrace time.Duration
}

var defaultTiming = timing{
	quietGrace:  time.Second,
	speechLimit: 5 * time.Second,
	replyPause:  500 * time.Millisecond,
	turnGrace:   800 * time.Millisecond,
}

// New returns the function that runs one session with these providers. It
// satisfies server.SessionFunc.
func New(recognizer provider.Recognizer, synthesizer provider.Synthesizer, responder provider.Responder, turnGrace time.Duration) func(context.Context, protocol.Connection) error {
	timing := defaultTiming
	timing.turnGrace = turnGrace
	return newSessionFunc(recognizer, synthesizer, responder, timing)
}

func newSessionFunc(recognizer provider.Recognizer, synthesizer provider.Synthesizer, responder provider.Responder, timing timing) func(context.Context, protocol.Connection) error {
	return func(ctx context.Context, connection protocol.Connection) error {
		ctx, cancel := context.WithCancel(ctx)
		c := &controller{
			ctx:               ctx,
			connection:        connection,
			recognizer:        recognizer,
			synthesizer:       synthesizer,
			responder:         responder,
			timing:            timing,
			events:            make(chan event),
			replies:           map[uint32]*reply{},
			unplayed:          map[uint32]uint32{},
			steerStreams:      map[uint32]*steerStream{},
			turnStream:        map[uint32]uint32{},
			orphaned:          map[uint32]error{},
			interruption:      stoppedTimer(),
			pause:             stoppedTimer(),
			pendingTimer:      stoppedTimer(),
			continuationTimer: stoppedTimer(),
		}
		if steerer, ok := responder.(provider.SteeringResponder); ok {
			c.steering = steerer.OpenSteering()
		}
		defer c.workers.Wait()
		defer cancel()
		return c.run()
	}
}

func stoppedTimer() *time.Timer {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	return timer
}

// event is work for the controller goroutine, which alone owns the session state
// and sends to the browser. That ordering guarantees no audio of a cancelled
// segment is sent after its playback.cancel.
type event func() error

type reply struct {
	// unspoken is text not yet long enough to form a phrase.
	unspoken string
	// muted replies are still shown but no longer spoken.
	muted bool
}

type phrase struct {
	turn uint32
	text string
}

type queuedResponse struct {
	turn uint32
	text string
}

type queuedInput struct {
	text   string
	source protocol.Source
}

type steerStream struct {
	request    uint32
	routed     uint32
	started    bool
	stoppable  bool
	correction bool
	confirmed  bool
	steeredAck bool
	stopped    bool
	cancelled  bool
	cancel     context.CancelFunc
}

type synthesis struct {
	turn    uint32
	segment uint32 // Zero until the first audio arrives.
	cancel  context.CancelFunc
}

type controller struct {
	ctx         context.Context
	connection  protocol.Connection
	recognizer  provider.Recognizer
	synthesizer provider.Synthesizer
	responder   provider.Responder
	timing      timing
	events      chan event
	workers     sync.WaitGroup

	// Recognition is opened by the first microphone frame, so a session that only
	// types never holds an idle stream.
	microphone        chan []byte
	stopRecognition   context.CancelFunc
	recognitionFailed bool
	utterance         string
	lastTurnText      string
	heardSinceTurn    bool

	// pending is finalized speech held for turnGrace while it stays visible as
	// the transcript. resumes counts local speech starts not yet matched by an
	// endpoint or withdrawn partial, and utterance holds recognized continuation
	// text. Either prevents submission while it is unresolved.
	pending              string
	pendingTimer         *time.Timer
	graceDeadline        time.Time
	graceRunning         bool
	resumes              int
	continuationTimer    *time.Timer
	continuationDeadline time.Time
	continuationRunning  bool

	turn uint32
	// responseQueue keeps submissions in order locally while one Respond is
	// active, so the next reaches the agent only after the previous returns.
	responseQueue []queuedResponse
	responding    bool
	replies       map[uint32]*reply // Only those still being generated.
	phrases       []phrase
	speaking      *synthesis
	segment       uint32
	unplayed      map[uint32]uint32 // Segment to the turn that owns it.

	// Steering state is used only when the responder supports it.
	steering         provider.Steering
	steerStreams     map[uint32]*steerStream // Keyed by the submitting turn.
	turnStream       map[uint32]uint32       // Turn to the stream that answers it.
	startingTurn     uint32                  // Stream awaiting its first chunk.
	cancelAvailable  uint32
	stopping         bool
	stopSequence     uint64
	stopTurn         uint32
	stopOwner        uint32
	stopTurnLimit    uint32
	stopPending      map[uint32]bool
	stopHeldSpeech   string
	stopHeldDeadline time.Time
	stopHeldHidden   bool
	stopInputs       []queuedInput
	stopApplied      bool
	orphaned         map[uint32]error // Correction streams whose reply waits for an older stream.

	// unanswered counts the speech.started messages awaiting playback.resume.
	unanswered   int
	userSpeaking bool
	// confirmed says words were recognized during the pause, which therefore
	// lasts until the user stops.
	confirmed    bool
	interruption *time.Timer
	pause        *time.Timer
}

func (c *controller) run() error {
	if err := c.send(protocol.Ready{}); err != nil {
		return err
	}
	c.start(c.receive)
	for {
		var err error
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case handle := <-c.events:
			err = handle()
		case <-c.interruption.C:
			err = c.answerSpeech()
		case <-c.pause.C:
			err = c.speakPausedSentences()
		case <-c.pendingTimer.C:
			err = c.graceElapsed()
		case <-c.continuationTimer.C:
			err = c.continuationExpired()
		}
		if err != nil {
			return err
		}
		c.speakNext()
	}
}

func (c *controller) start(work func()) {
	c.workers.Add(1)
	go func() {
		defer c.workers.Done()
		work()
	}()
}

// post hands an event to the controller goroutine. It fails only when ctx ends.
func (c *controller) post(ctx context.Context, handle event) error {
	select {
	case c.events <- handle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *controller) send(message protocol.ServerMessage) error {
	return c.connection.Send(c.ctx, message)
}

func (c *controller) fail(component protocol.Component, message string, cause error) error {
	log.Printf("%s: %v", component, cause)
	return c.send(protocol.Failure{Component: component, Message: message})
}

func (c *controller) receive() {
	for {
		message, err := c.connection.Receive(c.ctx)
		if err != nil {
			// A failed post means the session is already ending.
			_ = c.post(c.ctx, func() error { return err })
			return
		}
		if c.post(c.ctx, func() error { return c.handle(message) }) != nil {
			return
		}
	}
}

func (c *controller) handle(message protocol.ClientMessage) error {
	switch message := message.(type) {
	case protocol.Microphone:
		return c.hear(message.PCM)
	case protocol.TextInput:
		if text := strings.TrimSpace(message.Text); text != "" {
			if err := c.flushPending(); err != nil {
				return err
			}
			if c.stopping && c.stopHeldSpeech != "" {
				c.stopInputs = append(c.stopInputs, queuedInput{text, protocol.Typed})
				return nil
			}
			return c.submit(text, protocol.Typed)
		}
	case protocol.InputCancel:
		return c.cancelSteering(message.Turn)
	case protocol.SpeechStarted:
		c.unanswered++
		c.heardSinceTurn = true
		c.userSpeaking, c.confirmed = true, false
		c.interruption.Reset(c.timing.speechLimit)
		if c.pending != "" || c.stopHeldSpeech != "" || c.resumes > 0 {
			c.armContinuation(c.timing.speechLimit)
		}
		c.resumes++
	case protocol.SpeechEnded:
		c.userSpeaking = false
		if c.continuing() {
			c.armContinuation(c.timing.quietGrace)
		}
		if c.confirmed {
			return c.answerSpeech()
		}
		if c.unanswered > 0 {
			c.interruption.Reset(c.timing.quietGrace)
		}
	case protocol.PlaybackProgress:
		if message.Finished {
			delete(c.unplayed, message.Segment)
		}
	}
	return nil
}

func (c *controller) hear(pcm []byte) error {
	if c.recognitionFailed {
		return nil
	}
	if c.microphone == nil {
		ctx, cancel := context.WithCancel(c.ctx)
		c.microphone = make(chan []byte, microphoneQueueChunks)
		c.stopRecognition = cancel
		audio := c.microphone
		c.start(func() { c.recognize(ctx, audio) })
	}
	select {
	case c.microphone <- pcm:
		return nil
	default:
		return c.recognitionStopped(context.DeadlineExceeded)
	}
}

func (c *controller) recognize(ctx context.Context, audio <-chan []byte) {
	defer c.stopRecognition()
	failed := func(err error) {
		// A failed post means the session is already ending.
		_ = c.post(c.ctx, func() error { return c.recognitionStopped(err) })
	}
	stream, err := c.recognizer.Open(ctx)
	if err != nil {
		failed(err)
		return
	}
	received := make(chan struct{})
	go func() {
		defer close(received)
		for {
			transcript, err := stream.Receive(ctx)
			if err != nil {
				failed(err)
				c.stopRecognition()
				return
			}
			if c.post(ctx, func() error { return c.transcribe(transcript) }) != nil {
				return
			}
		}
	}()
	defer func() {
		<-received
		if err := stream.Close(); err != nil {
			log.Printf("close recognition: %v", err)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case pcm := <-audio:
			if err := stream.SendAudio(ctx, pcm); err != nil {
				failed(err)
				c.stopRecognition()
				return
			}
		}
	}
}

func (c *controller) recognitionStopped(cause error) error {
	if c.recognitionFailed {
		return nil
	}
	c.recognitionFailed = true
	c.stopRecognition()
	c.utterance = ""
	c.clearContinuation()
	if err := c.flushPending(); err != nil {
		return err
	}
	if err := c.answerSpeech(); err != nil {
		return err
	}
	if c.stopHeldSpeech != "" {
		c.stopHeldHidden = true
	}
	if err := c.send(protocol.Transcript{}); err != nil {
		return err
	}
	return c.fail(protocol.Recognizer, "Speech recognition stopped. Restart the session to use the microphone again.", cause)
}

func (c *controller) transcribe(transcript provider.Transcript) error {
	if c.recognitionFailed {
		return nil
	}
	text := strings.TrimSpace(transcript.Stable + transcript.Provisional)
	// A repeated boundary has nothing between it and the original, whereas a user
	// repeating themselves is heard again first.
	if transcript.EndOfTurn && !c.heardSinceTurn && text == c.lastTurnText {
		return nil
	}
	if !transcript.EndOfTurn {
		previous := c.utterance
		newWords := text != "" && text != previous
		c.utterance = text
		stable, provisional := c.transcriptFor(transcript)
		if c.stopHeldSpeech != "" {
			c.stopHeldHidden = true
		}
		if err := c.send(protocol.Transcript{Stable: stable, Provisional: provisional}); err != nil {
			return err
		}
		c.heardSinceTurn = c.heardSinceTurn || text != ""
		if newWords {
			return c.confirmSpeech()
		}
		if previous != "" && text == "" {
			c.resolveContinuation()
		}
		return c.ensurePendingGrace()
	}
	hadContinuationText := c.utterance != ""
	c.utterance = ""
	if text == "" {
		stable, provisional := c.transcriptFor(provider.Transcript{})
		if c.stopHeldSpeech != "" {
			c.stopHeldHidden = true
		}
		if err := c.send(protocol.Transcript{Stable: stable, Provisional: provisional}); err != nil {
			return err
		}
		if hadContinuationText {
			c.resolveContinuation()
		}
		if err := c.ensurePendingGrace(); err != nil {
			return err
		}
		return c.answerQuietSpeech()
	}
	c.lastTurnText, c.heardSinceTurn = text, false
	merged := joinSpeech(c.pending, text)
	c.pending = merged
	c.resolveContinuation()
	c.stopGrace()
	if c.stopHeldSpeech != "" {
		c.stopHeldHidden = true
	}
	if err := c.send(protocol.Transcript{Stable: merged}); err != nil {
		return err
	}
	if err := c.interrupt(); err != nil {
		return err
	}
	if err := c.startGrace(); err != nil {
		return err
	}
	return c.answerQuietSpeech()
}

// transcriptFor keeps held finalized speech visible while the recognizer
// continues the same utterance.
func (c *controller) transcriptFor(transcript provider.Transcript) (string, string) {
	if c.pending == "" {
		return transcript.Stable, transcript.Provisional
	}
	stable := strings.TrimSpace(transcript.Stable)
	if stable == "" {
		return c.pending, transcript.Provisional
	}
	return joinSpeech(c.pending, stable), transcript.Provisional
}

func joinSpeech(first, second string) string {
	first, second = strings.TrimSpace(first), strings.TrimSpace(second)
	switch {
	case first == "":
		return second
	case second == "":
		return first
	default:
		return first + " " + second
	}
}

// ensurePendingGrace submits or schedules the remaining endpoint grace once a
// continuation is gone, so noise cannot strand held speech or wait a full grace
// again after a fallback.
func (c *controller) ensurePendingGrace() error {
	if c.pending == "" || c.continuing() || c.utterance != "" {
		return nil
	}
	if c.timing.turnGrace <= 0 {
		return c.flushPending()
	}
	if !time.Now().Before(c.graceDeadline) {
		return c.flushPending()
	}
	if !c.graceRunning {
		c.graceRunning = true
		c.pendingTimer.Reset(time.Until(c.graceDeadline))
	}
	return nil
}

func (c *controller) continuing() bool {
	if c.pending != "" || c.stopHeldSpeech != "" {
		return c.resumes > 0 || c.utterance != ""
	}
	return c.resumes > 1
}

func (c *controller) armContinuation(duration time.Duration) {
	c.continuationDeadline = time.Now().Add(duration)
	c.continuationRunning = true
	c.continuationTimer.Reset(duration)
}

func (c *controller) stopContinuation() {
	if c.continuationRunning {
		c.continuationTimer.Stop()
		c.continuationRunning = false
	}
	c.continuationDeadline = time.Time{}
}

func (c *controller) clearContinuation() {
	c.resumes = 0
	c.stopContinuation()
}

func (c *controller) resolveContinuation() {
	if c.resumes > 0 {
		c.resumes--
	}
	if !c.continuing() {
		c.stopContinuation()
		return
	}
	if c.continuationRunning {
		return
	}
	if c.continuationDeadline.IsZero() {
		if c.userSpeaking {
			c.armContinuation(c.timing.speechLimit)
		} else {
			c.armContinuation(c.timing.quietGrace)
		}
		return
	}
	if !time.Now().Before(c.continuationDeadline) {
		c.clearContinuation()
	}
}

func (c *controller) continuationExpired() error {
	if !c.continuing() {
		c.stopContinuation()
		return nil
	}
	c.continuationRunning = false
	if c.utterance != "" && (c.pending != "" || c.stopHeldSpeech != "") {
		return nil
	}
	c.clearContinuation()
	return c.ensurePendingGrace()
}

func (c *controller) startGrace() error {
	if c.pending == "" {
		return nil
	}
	if c.timing.turnGrace <= 0 {
		return c.flushPending()
	}
	c.graceDeadline = time.Now().Add(c.timing.turnGrace)
	c.graceRunning = true
	c.pendingTimer.Reset(c.timing.turnGrace)
	return nil
}

func (c *controller) stopGrace() {
	if c.graceRunning {
		c.pendingTimer.Stop()
		c.graceRunning = false
	}
	c.graceDeadline = time.Time{}
}

func (c *controller) graceElapsed() error {
	if c.pending == "" || !c.graceRunning {
		return nil
	}
	c.graceRunning = false
	if c.continuing() || c.utterance != "" {
		return nil
	}
	return c.flushPending()
}

func (c *controller) flushPending() error {
	if c.pending == "" {
		return nil
	}
	text := c.pending
	c.pending = ""
	c.clearContinuation()
	c.stopGrace()
	if c.stopping && c.stopHeldSpeech != "" {
		c.stopInputs = append(c.stopInputs, queuedInput{text, protocol.Speech})
		return nil
	}
	return c.submit(text, protocol.Speech)
}

// confirmSpeech handles newly recognized words. Words that trail the end of
// detected speech release the pause at once.
func (c *controller) confirmSpeech() error {
	if err := c.interrupt(); err != nil {
		return err
	}
	if !c.userSpeaking {
		return c.answerSpeech()
	}
	c.confirmed = true
	c.interruption.Stop()
	return nil
}

// answerQuietSpeech releases the pause at a turn boundary. A boundary may belong
// to earlier speech than the user's current one, so while the user is speaking
// only speech.ended releases it.
func (c *controller) answerQuietSpeech() error {
	if c.userSpeaking {
		return nil
	}
	return c.answerSpeech()
}

// interrupt makes every reply so far obsolete as speech. The agent keeps
// working and the reply text keeps arriving.
func (c *controller) interrupt() error {
	for _, reply := range c.replies {
		reply.muted, reply.unspoken = true, ""
	}
	c.phrases = nil
	if c.speaking != nil {
		c.speaking.cancel()
		c.speaking = nil
	}
	audible := len(c.unplayed) > 0
	clear(c.unplayed)
	if audible {
		if err := c.send(protocol.PlaybackCancel{ThroughSegment: c.segment}); err != nil {
			return err
		}
	}
	return nil
}

// answerSpeech releases the browser's pause for every speech.started so far. It
// follows any playback.cancel, so that obsolete audio is gone before playback
// continues.
func (c *controller) answerSpeech() error {
	c.interruption.Stop()
	c.confirmed = false
	for ; c.unanswered > 0; c.unanswered-- {
		if err := c.send(protocol.PlaybackResume{}); err != nil {
			return err
		}
	}
	return nil
}

func (c *controller) submit(text string, source protocol.Source) error {
	if err := c.interrupt(); err != nil {
		return err
	}
	c.turn++
	turn := c.turn
	if source == protocol.Speech && c.stopHeldSpeech != "" {
		c.stopHeldHidden = true
	}
	if err := c.send(protocol.TurnSubmitted{Turn: turn, Text: text, Source: source}); err != nil {
		return err
	}
	c.replies[turn] = &reply{}
	c.responseQueue = append(c.responseQueue, queuedResponse{turn, text})
	if c.steering != nil {
		c.turnStream[turn] = turn
		c.dispatchSteering()
		return nil
	}
	c.respondNext()
	return nil
}

func (c *controller) respondNext() {
	if c.responding || len(c.responseQueue) == 0 || c.ctx.Err() != nil {
		return
	}
	request := c.responseQueue[0]
	c.responseQueue = c.responseQueue[1:]
	c.responding = true
	turn, text := request.turn, request.text
	c.start(func() {
		err := c.responder.Respond(c.ctx, text, func(delta string) error {
			return c.post(c.ctx, func() error { return c.extendReply(turn, delta) })
		})
		// A failed post means the session is already ending.
		_ = c.post(c.ctx, func() error { return c.finishResponse(turn, err) })
	})
}

func (c *controller) finishResponse(turn uint32, err error) error {
	c.responding = false
	if err := c.endReply(turn, err); err != nil {
		return err
	}
	c.respondNext()
	return nil
}

func (c *controller) dispatchSteering() {
	if c.steering == nil || c.stopping || c.startingTurn != 0 || len(c.responseQueue) == 0 || c.ctx.Err() != nil {
		return
	}
	request := c.responseQueue[0]
	c.responseQueue = c.responseQueue[1:]
	streamContext, cancel := context.WithCancel(c.ctx)
	correction := false
	for _, other := range c.steerStreams {
		if other.request < request.turn && !other.cancelled && !other.steeredAck {
			correction = true
			break
		}
	}
	stream := &steerStream{
		request:    request.turn,
		routed:     request.turn,
		correction: correction,
		confirmed:  !correction,
		cancel:     cancel,
	}
	c.steerStreams[request.turn] = stream
	c.turnStream[request.turn] = request.turn
	c.startingTurn = request.turn
	c.start(func() {
		defer cancel()
		err := c.steering.Respond(streamContext, request.turn, request.text, func(event provider.SteeringEvent) error {
			return c.post(c.ctx, func() error { return c.handleSteeringEvent(request.turn, event) })
		})
		_ = c.post(c.ctx, func() error { return c.finishSteering(request.turn, err) })
	})
}

func (c *controller) handleSteeringEvent(request uint32, event provider.SteeringEvent) error {
	stream := c.steerStreams[request]
	if stream == nil || stream.cancelled {
		return nil
	}
	switch event.Kind {
	case provider.SteeringStarted:
		stream.started = true
		stream.stoppable = event.Stoppable
		if c.startingTurn == request {
			c.startingTurn = 0
			c.dispatchSteering()
		}
		return c.updateCancelAvailable()
	case provider.SteeringDelta:
		if event.Request == request {
			stream.confirmed = true
		}
		if c.replies[event.Request] == nil {
			return nil
		}
		return c.extendReply(event.Request, event.Text)
	case provider.SteeringApplied:
		stream.confirmed = true
		if stream.routed != event.Target {
			if c.replies[stream.routed] != nil {
				if err := c.endReply(stream.routed, nil); err != nil {
					return err
				}
			}
			stream.routed = event.Target
		}
		c.turnStream[event.Target] = request
		if targetStream := c.steerStreams[event.Target]; targetStream != nil {
			targetStream.confirmed = true
		}
		delete(c.orphaned, event.Target)
		return c.updateCancelAvailable()
	case provider.SteeringSteered:
		stream.steeredAck = true
		stream.confirmed = true
		c.turnStream[request] = event.Target
		delete(c.orphaned, request)
		targetStream := c.steerStreams[event.Target]
		targetClosed := targetStream == nil || targetStream.cancelled || targetStream.stopped
		if targetClosed && c.replies[request] != nil {
			if err := c.endReply(request, nil); err != nil {
				return err
			}
		}
		return c.updateCancelAvailable()
	case provider.SteeringStopped:
		return c.handleSteeringStopped(request, stream)
	}
	return nil
}

func (c *controller) handleSteeringStopped(request uint32, stream *steerStream) error {
	stream.stopped = true
	if c.stopping && !c.stopApplied && c.streamStoppedForCancel(request, stream) {
		return c.applyCancelled()
	}
	if stream.cancelled {
		return nil
	}
	turns := c.turnsForStream(request)
	stream.cancelled = true
	stream.cancel()
	if len(turns) == 0 {
		return c.updateCancelAvailable()
	}
	if err := c.silenceTurns(turns); err != nil {
		return err
	}
	if err := c.endReplies(turns, nil); err != nil {
		return err
	}
	if err := c.settleDeferred(); err != nil {
		return err
	}
	return c.updateCancelAvailable()
}

func (c *controller) finishSteering(request uint32, err error) error {
	stream := c.steerStreams[request]
	if stream == nil {
		if c.startingTurn == request {
			c.startingTurn = 0
			c.dispatchSteering()
		}
		return c.updateCancelAvailable()
	}
	delete(c.steerStreams, request)
	stream.cancel()
	wasStarting := c.startingTurn == request
	if wasStarting {
		c.startingTurn = 0
	}
	if stream.cancelled {
		if err := c.settleDeferred(); err != nil {
			return err
		}
		if wasStarting {
			c.dispatchSteering()
		}
		return c.updateCancelAvailable()
	}
	if !stream.started {
		if err := c.endReplies([]uint32{request}, err); err != nil {
			return err
		}
	} else if stream.steeredAck {
		if err != nil {
			if failure := c.fail(protocol.Responder, replyFailureMessage, err); failure != nil {
				return failure
			}
		}
	} else if stream.correction && !stream.confirmed && c.hasOlderActiveStream(request) && c.turnStream[request] == request && c.replies[request] != nil {
		turns := c.turnsForStream(request)
		others := slices.DeleteFunc(turns, func(turn uint32) bool { return turn == request })
		if len(others) > 0 {
			if err := c.endReplies(others, err); err != nil {
				return err
			}
		}
		c.orphaned[request] = err
	} else {
		turns := c.turnsForStream(request)
		if err := c.endReplies(turns, err); err != nil {
			return err
		}
	}
	if err := c.settleDeferred(); err != nil {
		return err
	}
	if wasStarting {
		c.dispatchSteering()
	}
	return c.updateCancelAvailable()
}

func (c *controller) settleDeferred() error {
	for turn, err := range c.orphaned {
		if c.replies[turn] == nil {
			delete(c.orphaned, turn)
			continue
		}
		if c.hasOlderActiveStream(turn) {
			continue
		}
		if endErr := c.endReplies([]uint32{turn}, err); endErr != nil {
			return endErr
		}
		delete(c.orphaned, turn)
	}
	return nil
}

func (c *controller) turnsForStream(owner uint32) []uint32 {
	var turns []uint32
	for turn := range c.replies {
		if c.turnStream[turn] == owner {
			turns = append(turns, turn)
		}
	}
	slices.Sort(turns)
	return turns
}

func (c *controller) cancellableSteeringTurn() uint32 {
	var chosen *steerStream
	for _, stream := range c.steerStreams {
		if !stream.started || !stream.stoppable || stream.cancelled || stream.steeredAck {
			continue
		}
		if stream.correction && !stream.confirmed && c.hasOlderActiveStream(stream.request) {
			continue
		}
		if chosen == nil || stream.request < chosen.request {
			chosen = stream
		}
	}
	if chosen == nil {
		return 0
	}
	var latest uint32
	for turn := range c.replies {
		if c.turnStream[turn] == chosen.request && turn > latest {
			latest = turn
		}
	}
	return latest
}

func (c *controller) hasOlderActiveStream(turn uint32) bool {
	for request, stream := range c.steerStreams {
		if request < turn && !stream.cancelled && !stream.steeredAck && !stream.stopped {
			return true
		}
	}
	return false
}

func (c *controller) setCancelAvailable(turn uint32) error {
	if c.cancelAvailable == turn {
		return nil
	}
	c.cancelAvailable = turn
	return c.send(protocol.CancelAvailable{Turn: turn})
}

func (c *controller) updateCancelAvailable() error {
	if c.steering == nil || c.stopping {
		return nil
	}
	return c.setCancelAvailable(c.cancellableSteeringTurn())
}

func (c *controller) cancelSteering(turn uint32) error {
	if c.steering == nil {
		return c.fail(protocol.Responder, "Cancellation is not available for this reply.", errors.New("steering is disabled"))
	}
	if c.stopping {
		return c.fail(protocol.Responder, "Cancellation is already in progress.", errors.New("cancellation is already in progress"))
	}
	if turn == 0 || turn != c.cancelAvailable {
		return c.fail(protocol.Responder, "Cancellation is no longer available.", errors.New("stale cancellation request"))
	}
	owner, found := c.turnStream[turn]
	stream := c.steerStreams[owner]
	if !found || stream == nil || !stream.started || !stream.stoppable || stream.cancelled {
		if failure := c.fail(protocol.Responder, "Cancellation is no longer available.", errors.New("stale cancellation target")); failure != nil {
			return failure
		}
		return c.updateCancelAvailable()
	}
	c.stopping = true
	c.stopTurn = turn
	c.stopOwner = owner
	c.stopTurnLimit = c.turn
	c.stopPending = map[uint32]bool{}
	for _, queued := range c.responseQueue {
		c.stopPending[queued.turn] = true
	}
	c.stopHeldSpeech, c.stopHeldDeadline, c.stopHeldHidden = "", time.Time{}, false
	c.stopInputs = nil
	c.detachHeldSpeech()
	c.stopApplied = false
	c.stopSequence++
	sequence := c.stopSequence
	c.start(func() {
		result, err := c.steering.Stop(c.ctx, owner)
		_ = c.post(c.ctx, func() error { return c.finishStop(sequence, result, err) })
	})
	return nil
}

func (c *controller) finishStop(sequence uint64, result provider.StopResult, err error) error {
	if sequence != c.stopSequence {
		return nil
	}
	if c.ctx.Err() != nil {
		return c.ctx.Err()
	}
	if c.stopApplied {
		c.stopping = false
		if failure := c.reportStopOutcome(result, err); failure != nil {
			return failure
		}
		c.dispatchSteering()
		return nil
	}
	if err != nil || result == provider.StopIgnored {
		if failure := c.reportStopOutcome(result, err); failure != nil {
			return failure
		}
		if restoreErr := c.restoreCancelledInputs(); restoreErr != nil {
			return restoreErr
		}
		c.stopping = false
		if updateErr := c.updateCancelAvailable(); updateErr != nil {
			return updateErr
		}
		c.dispatchSteering()
		return nil
	}
	c.stopping = false
	return c.applyCancelled()
}

func (c *controller) reportStopOutcome(result provider.StopResult, err error) error {
	switch {
	case err == nil && result == provider.StopStopped:
		return nil
	case errors.Is(err, provider.ErrStopStale):
		return c.fail(protocol.Responder, "Cancellation is no longer available.", err)
	case errors.Is(err, provider.ErrStopUnsupported):
		return c.fail(protocol.Responder, "Cancellation is not available for this reply.", err)
	case err != nil:
		return c.fail(protocol.Responder, "Cancellation failed. The reply may still continue.", err)
	default:
		return c.fail(protocol.Responder, "Cancellation was not applied. The reply may still continue.", errors.New("Stavrobot ignored stop control"))
	}
}

func (c *controller) streamStoppedForCancel(request uint32, stream *steerStream) bool {
	if request == c.stopOwner || c.turnStream[request] == c.stopOwner {
		return true
	}
	return request > c.stopOwner && request <= c.stopTurnLimit && !stream.confirmed
}

func (c *controller) streamBelongsToCancel(request uint32, stream *steerStream) bool {
	return request == c.stopOwner || c.turnStream[request] == c.stopOwner || stream.stopped
}

func (c *controller) applyCancelled() error {
	c.stopApplied = true
	c.stopping = false
	affectedStreams := map[uint32]bool{}
	for request, stream := range c.steerStreams {
		if c.streamBelongsToCancel(request, stream) {
			affectedStreams[request] = true
			stream.cancelled = true
			stream.cancel()
		}
	}
	kept := c.responseQueue[:0]
	for _, queued := range c.responseQueue {
		if !c.stopPending[queued.turn] {
			kept = append(kept, queued)
		}
	}
	c.responseQueue = kept
	var turns []uint32
	for replyTurn := range c.replies {
		if replyTurn > c.stopTurnLimit && !c.stopPending[replyTurn] {
			continue
		}
		if c.turnStream[replyTurn] == c.stopOwner || affectedStreams[replyTurn] || c.stopPending[replyTurn] || replyTurn == c.stopTurn {
			turns = append(turns, replyTurn)
		}
	}
	slices.Sort(turns)
	if err := c.silenceTurns(turns); err != nil {
		return err
	}
	if err := c.discardHeldSpeech(); err != nil {
		return err
	}
	if err := c.endReplies(turns, nil); err != nil {
		return err
	}
	if err := c.settleDeferred(); err != nil {
		return err
	}
	c.stopPending = nil
	c.clearStopHeldSpeech()
	if err := c.updateCancelAvailable(); err != nil {
		return err
	}
	if err := c.flushStopInputs(); err != nil {
		return err
	}
	c.dispatchSteering()
	return nil
}

func (c *controller) flushStopInputs() error {
	inputs := c.stopInputs
	c.stopInputs = nil
	for _, input := range inputs {
		if err := c.submit(input.text, input.source); err != nil {
			return err
		}
	}
	return nil
}

func (c *controller) silenceTurns(turns []uint32) error {
	affected := make(map[uint32]bool, len(turns))
	for _, turn := range turns {
		affected[turn] = true
	}
	for turn, reply := range c.replies {
		if affected[turn] {
			reply.muted, reply.unspoken = true, ""
		}
	}
	c.phrases = slices.DeleteFunc(c.phrases, func(p phrase) bool { return affected[p.turn] })
	if c.speaking != nil && affected[c.speaking.turn] {
		c.speaking.cancel()
		c.speaking = nil
	}
	var through uint32
	for segment, turn := range c.unplayed {
		if affected[turn] && segment > through {
			through = segment
		}
	}
	if through == 0 {
		return nil
	}
	for segment := range c.unplayed {
		if segment <= through {
			delete(c.unplayed, segment)
		}
	}
	return c.send(protocol.PlaybackCancel{ThroughSegment: through})
}

func (c *controller) detachHeldSpeech() {
	if c.pending == "" {
		return
	}
	c.stopHeldSpeech = c.pending
	c.stopHeldDeadline = c.graceDeadline
	c.pending = ""
	c.stopGrace()
}

func (c *controller) clearStopHeldSpeech() {
	c.stopHeldSpeech, c.stopHeldDeadline, c.stopHeldHidden = "", time.Time{}, false
}

func (c *controller) restoreCancelledInputs() error {
	if c.stopHeldSpeech != "" {
		if len(c.stopInputs) == 0 {
			return c.restoreHeldPending()
		}
		old := c.stopHeldSpeech
		c.clearStopHeldSpeech()
		if err := c.send(protocol.Transcript{Stable: old}); err != nil {
			return err
		}
		if err := c.submit(old, protocol.Speech); err != nil {
			return err
		}
	}
	inputs := c.stopInputs
	c.stopInputs = nil
	for _, input := range inputs {
		if err := c.submit(input.text, input.source); err != nil {
			return err
		}
	}
	c.stopPending = nil
	return nil
}

func (c *controller) restoreHeldPending() error {
	old, deadline := c.stopHeldSpeech, c.stopHeldDeadline
	c.clearStopHeldSpeech()
	hadPending := c.pending != ""
	c.pending = joinSpeech(old, c.pending)
	if !hadPending && c.graceDeadline.IsZero() {
		c.graceDeadline = deadline
		c.graceRunning = false
	}
	if err := c.send(protocol.Transcript{Stable: c.pending, Provisional: c.utterance}); err != nil {
		return err
	}
	c.stopPending = nil
	return c.ensurePendingGrace()
}

func (c *controller) discardHeldSpeech() error {
	if c.stopHeldSpeech == "" {
		return nil
	}
	hidden := c.stopHeldHidden
	c.clearStopHeldSpeech()
	if c.pending != "" || hidden {
		return nil
	}
	if c.utterance == "" {
		return c.send(protocol.Transcript{})
	}
	return c.send(protocol.Transcript{Provisional: c.utterance})
}

func (c *controller) extendReply(turn uint32, delta string) error {
	if err := c.send(protocol.ReplyDelta{Turn: turn, Text: delta}); err != nil {
		return err
	}
	reply := c.replies[turn]
	if reply.muted {
		return nil
	}
	var phrases []string
	phrases, reply.unspoken = splitPhrases(reply.unspoken + delta)
	c.pause.Reset(c.timing.replyPause)
	return c.queue(turn, reply, phrases...)
}

func (c *controller) endReply(turn uint32, err error) error {
	return c.endReplies([]uint32{turn}, err)
}

func (c *controller) endReplies(turns []uint32, err error) error {
	slices.Sort(turns)
	ended := make([]uint32, 0, len(turns))
	for _, turn := range turns {
		reply := c.replies[turn]
		if reply == nil {
			continue
		}
		if queueErr := c.queue(turn, reply, reply.unspoken); queueErr != nil {
			return queueErr
		}
		delete(c.replies, turn)
		delete(c.turnStream, turn)
		ended = append(ended, turn)
	}
	if err != nil {
		if failure := c.fail(protocol.Responder, replyFailureMessage, err); failure != nil {
			return failure
		}
	}
	for _, turn := range ended {
		if sendErr := c.send(protocol.ReplyEnd{Turn: turn}); sendErr != nil {
			return sendErr
		}
	}
	return nil
}

func (c *controller) speakPausedSentences() error {
	for turn, reply := range c.replies {
		if endsSentence(reply.unspoken) {
			text := reply.unspoken
			reply.unspoken = ""
			if err := c.queue(turn, reply, text); err != nil {
				return err
			}
		}
	}
	return nil
}

// queue adds phrases to be spoken. A reply that overflows the queue is spoken up
// to that point and no further.
func (c *controller) queue(turn uint32, reply *reply, texts ...string) error {
	for _, text := range texts {
		if !speakable(text) {
			continue
		}
		if len(c.phrases) == maximumQueuedPhrases {
			reply.muted, reply.unspoken = true, ""
			return c.send(protocol.Failure{Component: protocol.Synthesizer, Message: "The reply is too long to read aloud. The full reply is shown as text."})
		}
		c.phrases = append(c.phrases, phrase{turn, strings.TrimSpace(text)})
	}
	return nil
}

func (c *controller) speakNext() {
	if c.speaking != nil || len(c.phrases) == 0 || len(c.unplayed) >= maximumUnplayedSegments {
		return
	}
	next := c.phrases[0]
	c.phrases = c.phrases[1:]
	ctx, cancel := context.WithCancel(c.ctx)
	job := &synthesis{turn: next.turn, cancel: cancel}
	c.speaking = job
	c.start(func() {
		defer cancel()
		err := c.synthesizer.Synthesize(ctx, next.text, func(pcm []byte) error {
			chunk := slices.Clone(pcm)
			return c.post(ctx, func() error { return c.play(job, next.text, chunk) })
		})
		// A failed post means this audio is obsolete.
		_ = c.post(ctx, func() error { return c.endSegment(job, err) })
	})
}

func (c *controller) play(job *synthesis, text string, pcm []byte) error {
	if c.speaking != job || len(pcm) == 0 {
		return nil
	}
	// A segment is announced only once it has audio, so that the browser never
	// waits to finish playing an empty one.
	if job.segment == 0 {
		c.segment++
		job.segment = c.segment
		c.unplayed[job.segment] = job.turn
		if err := c.send(protocol.SegmentStart{Turn: job.turn, Segment: job.segment, Text: text}); err != nil {
			return err
		}
	}
	return c.connection.SendAudio(c.ctx, job.segment, pcm)
}

func (c *controller) endSegment(job *synthesis, err error) error {
	if c.speaking != job {
		return nil
	}
	c.speaking = nil
	if job.segment != 0 {
		if err := c.send(protocol.SegmentEnd{Segment: job.segment}); err != nil {
			return err
		}
	}
	if err == nil {
		return nil
	}
	// Speaking the rest of a reply with a gap in it would mislead.
	if reply := c.replies[job.turn]; reply != nil {
		reply.muted, reply.unspoken = true, ""
	}
	c.phrases = slices.DeleteFunc(c.phrases, func(p phrase) bool { return p.turn == job.turn })
	return c.fail(protocol.Synthesizer, "Speech output failed. The reply is shown as text.", err)
}
