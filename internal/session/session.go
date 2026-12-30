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
	// readyLifetime is how long a prepared synthesis connection waits unused.
	readyLifetime time.Duration
}

var defaultTiming = timing{
	quietGrace:  time.Second,
	speechLimit: 5 * time.Second,
	// Assistant text usually arrives in parts well under 150 ms apart, so this
	// still keeps "3." and "5" together while adding little delay to a sentence
	// that ends the text so far, such as a short reply before a tool call.
	replyPause: 150 * time.Millisecond,
	turnGrace:  800 * time.Millisecond,
	// Soniox closes idle synthesis connections after 40 seconds, so close an
	// unused prepared one before that without sending keepalives.
	readyLifetime: 30 * time.Second,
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
			turnTimings:       map[uint32]*turnTiming{},
			awaitingSpoken:    map[uint32]bool{},
			unplayed:          map[uint32]uint32{},
			steerStreams:      map[uint32]*steerStream{},
			turnStream:        map[uint32]uint32{},
			orphaned:          map[uint32]error{},
			seenToolCallIDs:   map[string]bool{},
			interruption:      stoppedTimer(),
			pause:             stoppedTimer(),
			pendingTimer:      stoppedTimer(),
			continuationTimer: stoppedTimer(),
			preparedTimer:     stoppedTimer(),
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

// turnTiming records the latency milestones of one turn. A turn that produces
// no audio never logs these, so its entry is dropped when the turn is spoken.
type turnTiming struct {
	// speechEnded is zero for typed and tool turns.
	speechEnded time.Time
	submitted   time.Time
	firstReply  time.Time
	firstPhrase time.Time
}

type queuedResponse struct {
	turn    uint32
	request provider.Request
}

type toolBatch struct {
	calls []provider.ToolCall
}

type steerStream struct {
	request    uint32
	routed     uint32
	started    bool
	correction bool
	confirmed  bool
	steeredAck bool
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
	pendingEnded         time.Time
	pendingTimer         *time.Timer
	graceDeadline        time.Time
	graceRunning         bool
	resumes              int
	continuationTimer    *time.Timer
	continuationDeadline time.Time
	continuationRunning  bool

	turn        uint32
	turnTimings map[uint32]*turnTiming
	// prepared is a synthesis connection opened while the assistant thinks. It
	// belongs to this session, and at most one is held at a time.
	prepared         provider.PreparedSynthesizer
	preparedDeadline time.Time
	preparedTimer    *time.Timer
	// responseQueue keeps submissions in order locally while one Respond is
	// active, so the next reaches the agent only after the previous returns.
	responseQueue  []queuedResponse
	responding     bool
	replies        map[uint32]*reply // Only those still being generated.
	awaitingSpoken map[uint32]bool   // Turns whose ReplyEnd was sent but speech may remain.
	phrases        []phrase
	speaking       *synthesis
	segment        uint32
	unplayed       map[uint32]uint32 // Segment to the turn that owns it.

	tools              []provider.ToolDefinition
	toolsDeclared      bool
	inputSeen          bool
	seenToolCallIDs    map[string]bool
	pendingToolBatches []toolBatch

	// Steering state is used only when the responder supports it.
	steering     provider.Steering
	steerStreams map[uint32]*steerStream // Keyed by the submitting turn.
	turnStream   map[uint32]uint32       // Turn to the stream that answers it.
	startingTurn uint32                  // Stream awaiting its first chunk.
	orphaned     map[uint32]error        // Correction streams whose reply waits for an older stream.

	// unanswered counts the speech.started messages awaiting playback.resume.
	unanswered   int
	userSpeaking bool
	// confirmed says words were recognized during the duck, which therefore
	// lasts until the user stops.
	confirmed    bool
	interruption *time.Timer
	pause        *time.Timer
}

func (c *controller) run() error {
	defer c.closePrepared()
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
		case <-c.preparedTimer.C:
			c.expirePrepared()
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
		c.inputSeen = true
		return c.hear(message.PCM)
	case protocol.TextInput:
		if text := strings.TrimSpace(message.Text); text != "" {
			c.inputSeen = true
			if err := c.flushPending(); err != nil {
				return err
			}
			return c.submit(text, protocol.Typed, time.Time{})
		}
	case protocol.SpeechStarted:
		c.inputSeen = true
		c.unanswered++
		c.heardSinceTurn = true
		c.userSpeaking, c.confirmed = true, false
		c.interruption.Reset(c.timing.speechLimit)
		if c.pending != "" || c.resumes > 0 {
			c.armContinuation(c.timing.speechLimit)
		}
		c.resumes++
	case protocol.SpeechEnded:
		c.inputSeen = true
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
			return c.finishSpokenTurns()
		}
	case protocol.ToolsDeclare:
		return c.declareTools(message)
	case protocol.ToolResults:
		c.inputSeen = true
		if message.Malformed {
			return c.rejectToolResults(errors.New("tool results are malformed"))
		}
		return c.acceptToolResults(message)
	}
	return nil
}

func (c *controller) declareTools(message protocol.ToolsDeclare) error {
	if c.toolsDeclared || c.inputSeen {
		return c.fail(protocol.Session, "Tools can only be declared once, before input.", errors.New("tool declaration out of order"))
	}
	seen := make(map[string]bool, len(message.Tools))
	for _, tool := range message.Tools {
		if tool.Type != "function" {
			return c.fail(protocol.Session, "The tool declaration is invalid.", errors.New("tool type is not function"))
		}
		if strings.TrimSpace(tool.Function.Name) == "" {
			return c.fail(protocol.Session, "The tool declaration is invalid.", errors.New("tool name is empty"))
		}
		if seen[tool.Function.Name] {
			return c.fail(protocol.Session, "The tool declaration is invalid.", errors.New("duplicate tool name"))
		}
		seen[tool.Function.Name] = true
	}
	c.tools = slices.Clone(message.Tools)
	c.toolsDeclared = true
	return nil
}

func (c *controller) acceptToolResults(message protocol.ToolResults) error {
	if len(message.Results) == 0 {
		return c.rejectToolResults(errors.New("tool results are empty"))
	}
	contents := make(map[string]string, len(message.Results))
	for _, result := range message.Results {
		if result.ID == "" {
			return c.rejectToolResults(errors.New("tool result has no call id"))
		}
		if _, found := contents[result.ID]; found {
			return c.rejectToolResults(errors.New("duplicate tool result id"))
		}
		contents[result.ID] = result.Content
	}
	index := -1
	for candidate, batch := range c.pendingToolBatches {
		if len(batch.calls) != len(contents) {
			continue
		}
		matched := true
		for _, call := range batch.calls {
			if _, found := contents[call.ID]; !found {
				matched = false
				break
			}
		}
		if matched {
			index = candidate
			break
		}
	}
	if index < 0 {
		return c.rejectToolResults(errors.New("tool results match no pending calls"))
	}
	batch := c.pendingToolBatches[index]
	c.pendingToolBatches = slices.Delete(c.pendingToolBatches, index, index+1)
	results := make([]provider.ToolResult, 0, len(batch.calls))
	for _, call := range batch.calls {
		results = append(results, provider.ToolResult{ID: call.ID, Content: contents[call.ID]})
	}
	return c.submitToolResults(batch.calls, results)
}

func (c *controller) rejectToolResults(cause error) error {
	return c.fail(protocol.Session, "The tool results did not match the pending tool calls.", cause)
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
	c.pendingEnded = time.Now()
	c.resolveContinuation()
	c.stopGrace()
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
	if c.pending != "" {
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
	if c.utterance != "" && c.pending != "" {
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
	ended := c.pendingEnded
	c.pending = ""
	c.pendingEnded = time.Time{}
	c.clearContinuation()
	c.stopGrace()
	return c.submit(text, protocol.Speech, ended)
}

// confirmSpeech handles newly recognized words. Words that trail the end of
// detected speech release the duck at once.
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

// answerQuietSpeech releases the duck at a turn boundary. A boundary may belong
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
	return c.finishSpokenTurns()
}

// answerSpeech releases the browser's duck for every speech.started so far. It
// follows any playback.cancel, so that obsolete audio is gone before playback
// returns to full volume.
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

func (c *controller) submit(text string, source protocol.Source, speechEnded time.Time) error {
	if err := c.interrupt(); err != nil {
		return err
	}
	return c.submitTurn(source, text, provider.Request{
		Text:  text,
		Tools: slices.Clone(c.tools),
	}, speechEnded)
}

func (c *controller) submitToolResults(calls []provider.ToolCall, results []provider.ToolResult) error {
	return c.submitTurn(protocol.Tool, "", provider.Request{
		Tools:       slices.Clone(c.tools),
		ToolCalls:   slices.Clone(calls),
		ToolResults: slices.Clone(results),
	}, time.Time{})
}

func (c *controller) submitTurn(source protocol.Source, text string, request provider.Request, speechEnded time.Time) error {
	c.turn++
	turn := c.turn
	c.turnTimings[turn] = &turnTiming{speechEnded: speechEnded, submitted: time.Now()}
	c.prepareSynthesis()
	if err := c.send(protocol.TurnSubmitted{Turn: turn, Text: text, Source: source}); err != nil {
		return err
	}
	c.replies[turn] = &reply{}
	c.responseQueue = append(c.responseQueue, queuedResponse{turn: turn, request: request})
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
	response := c.responseQueue[0]
	c.responseQueue = c.responseQueue[1:]
	c.responding = true
	c.start(func() {
		var err error
		if extended, ok := c.responder.(provider.RequestResponder); ok {
			err = extended.RespondRequest(c.ctx, response.request, func(event provider.ResponseEvent) error {
				return c.post(c.ctx, func() error { return c.handleResponseEvent(response.turn, event) })
			})
		} else {
			err = c.responder.Respond(c.ctx, response.request.Text, func(delta string) error {
				return c.post(c.ctx, func() error { return c.extendReply(response.turn, delta) })
			})
		}
		// A failed post means the session is already ending.
		_ = c.post(c.ctx, func() error { return c.finishResponse(response.turn, err) })
	})
}

func (c *controller) handleResponseEvent(turn uint32, event provider.ResponseEvent) error {
	if event.Text != "" {
		if err := c.extendReply(turn, event.Text); err != nil {
			return err
		}
	}
	if len(event.ToolCalls) > 0 {
		return c.reportToolCalls(turn, event.ToolCalls)
	}
	return nil
}

func (c *controller) reportToolCalls(turn uint32, calls []provider.ToolCall) error {
	if len(calls) == 0 {
		return nil
	}
	reply := c.replies[turn]
	if reply == nil {
		return nil
	}
	copied := slices.Clone(calls)
	if err := c.validateToolCalls(copied); err != nil {
		return c.fail(protocol.Responder, replyFailureMessage, err)
	}
	if !reply.muted && reply.unspoken != "" {
		if err := c.queue(turn, reply, reply.unspoken); err != nil {
			return err
		}
		reply.unspoken = ""
	}
	if err := c.send(protocol.ToolCalls{Turn: turn, Calls: copied}); err != nil {
		return err
	}
	for _, call := range copied {
		c.seenToolCallIDs[call.ID] = true
	}
	c.pendingToolBatches = append(c.pendingToolBatches, toolBatch{calls: copied})
	return nil
}

func (c *controller) validateToolCalls(calls []provider.ToolCall) error {
	declared := make(map[string]bool, len(c.tools))
	for _, tool := range c.tools {
		declared[tool.Function.Name] = true
	}
	seen := make(map[string]bool, len(calls))
	for _, call := range calls {
		if strings.TrimSpace(call.ID) == "" {
			return errors.New("provider tool call has no id")
		}
		if !declared[call.Name] {
			return errors.New("provider called an undeclared tool")
		}
		if seen[call.ID] || c.seenToolCallIDs[call.ID] {
			return errors.New("provider reused a tool call id")
		}
		seen[call.ID] = true
	}
	return nil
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
	if c.steering == nil || c.startingTurn != 0 || len(c.responseQueue) == 0 || c.ctx.Err() != nil {
		return
	}
	response := c.responseQueue[0]
	c.responseQueue = c.responseQueue[1:]
	streamContext, cancel := context.WithCancel(c.ctx)
	correction := false
	for _, other := range c.steerStreams {
		if other.request < response.turn && !other.steeredAck {
			correction = true
			break
		}
	}
	stream := &steerStream{
		request:    response.turn,
		routed:     response.turn,
		correction: correction,
		confirmed:  !correction,
	}
	c.steerStreams[response.turn] = stream
	c.turnStream[response.turn] = response.turn
	c.startingTurn = response.turn
	c.start(func() {
		defer cancel()
		var err error
		if extended, ok := c.steering.(provider.RequestSteering); ok {
			err = extended.RespondRequest(streamContext, response.turn, response.request, func(event provider.SteeringEvent) error {
				return c.post(c.ctx, func() error { return c.handleSteeringEvent(response.turn, event) })
			})
		} else {
			err = c.steering.Respond(streamContext, response.turn, response.request.Text, func(event provider.SteeringEvent) error {
				return c.post(c.ctx, func() error { return c.handleSteeringEvent(response.turn, event) })
			})
		}
		_ = c.post(c.ctx, func() error { return c.finishSteering(response.turn, err) })
	})
}

func (c *controller) handleSteeringEvent(request uint32, event provider.SteeringEvent) error {
	stream := c.steerStreams[request]
	if stream == nil {
		return nil
	}
	switch event.Kind {
	case provider.SteeringStarted:
		stream.started = true
		if c.startingTurn == request {
			c.startingTurn = 0
			c.dispatchSteering()
		}
		return nil
	case provider.SteeringDelta:
		if event.Request == request {
			stream.confirmed = true
		}
		if c.replies[event.Request] == nil {
			return nil
		}
		return c.extendReply(event.Request, event.Text)
	case provider.SteeringToolCalls:
		if event.Request == request {
			stream.confirmed = true
		}
		if c.replies[event.Request] == nil {
			return nil
		}
		return c.reportToolCalls(event.Request, event.ToolCalls)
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
		return nil
	case provider.SteeringSteered:
		stream.steeredAck = true
		stream.confirmed = true
		c.turnStream[request] = event.Target
		delete(c.orphaned, request)
		targetStream := c.steerStreams[event.Target]
		if targetStream == nil && c.replies[request] != nil {
			if err := c.endReply(request, nil); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
}

func (c *controller) finishSteering(request uint32, err error) error {
	stream := c.steerStreams[request]
	if stream == nil {
		if c.startingTurn == request {
			c.startingTurn = 0
			c.dispatchSteering()
		}
		return nil
	}
	delete(c.steerStreams, request)
	wasStarting := c.startingTurn == request
	if wasStarting {
		c.startingTurn = 0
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
	return nil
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

func (c *controller) hasOlderActiveStream(turn uint32) bool {
	for request, stream := range c.steerStreams {
		if request < turn && !stream.steeredAck {
			return true
		}
	}
	return false
}

func (c *controller) extendReply(turn uint32, delta string) error {
	if timing := c.turnTimings[turn]; timing != nil && timing.firstReply.IsZero() && delta != "" {
		timing.firstReply = time.Now()
	}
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
		c.awaitingSpoken[turn] = true
	}
	return c.finishSpokenTurns()
}

// hasPendingAudio reports whether a turn still has a phrase waiting, active
// synthesis, or a segment the browser has not finished or discarded.
func (c *controller) hasPendingAudio(turn uint32) bool {
	if c.speaking != nil && c.speaking.turn == turn {
		return true
	}
	for _, queued := range c.phrases {
		if queued.turn == turn {
			return true
		}
	}
	for _, owner := range c.unplayed {
		if owner == turn {
			return true
		}
	}
	return false
}

// finishSpokenTurns sends ReplySpoken once per ended turn whose audio is gone.
// Ready turns are sorted so messages leave in turn order when endings overlap.
func (c *controller) finishSpokenTurns() error {
	turns := make([]uint32, 0, len(c.awaitingSpoken))
	for turn := range c.awaitingSpoken {
		if !c.hasPendingAudio(turn) {
			turns = append(turns, turn)
		}
	}
	slices.Sort(turns)
	for _, turn := range turns {
		delete(c.awaitingSpoken, turn)
		delete(c.turnTimings, turn)
		if err := c.send(protocol.ReplySpoken{Turn: turn}); err != nil {
			return err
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
		if timing := c.turnTimings[turn]; timing != nil && timing.firstPhrase.IsZero() {
			timing.firstPhrase = time.Now()
		}
		c.phrases = append(c.phrases, phrase{turn, strings.TrimSpace(text)})
	}
	return nil
}

func (c *controller) prepareSynthesis() {
	if c.prepared != nil {
		return
	}
	preparer, ok := c.synthesizer.(provider.PreparingSynthesizer)
	if !ok {
		return
	}
	now := time.Now()
	c.prepared = preparer.Prepare(c.ctx)
	c.preparedDeadline = now.Add(c.timing.readyLifetime)
	c.preparedTimer.Reset(c.timing.readyLifetime)
}

func (c *controller) expirePrepared() {
	if c.prepared == nil {
		return
	}
	c.prepared.Close()
	c.prepared = nil
	c.preparedDeadline = time.Time{}
}

func (c *controller) closePrepared() {
	c.preparedTimer.Stop()
	if c.prepared == nil {
		return
	}
	c.prepared.Close()
	c.prepared = nil
	c.preparedDeadline = time.Time{}
}

func (c *controller) speakNext() {
	if c.speaking != nil || len(c.phrases) == 0 || len(c.unplayed) >= maximumUnplayedSegments {
		return
	}
	next := c.phrases[0]
	c.phrases = c.phrases[1:]
	synth := c.synthesizer
	if c.prepared != nil {
		c.preparedTimer.Stop()
		if time.Now().Before(c.preparedDeadline) {
			synth = c.prepared
		} else {
			c.prepared.Close()
		}
		c.prepared = nil
		c.preparedDeadline = time.Time{}
	}
	ctx, cancel := context.WithCancel(c.ctx)
	job := &synthesis{turn: next.turn, cancel: cancel}
	c.speaking = job
	c.start(func() {
		defer cancel()
		err := synth.Synthesize(ctx, next.text, func(pcm []byte) error {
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
		c.logTurnTiming(job.turn, time.Now())
		if err := c.send(protocol.SegmentStart{Turn: job.turn, Segment: job.segment, Text: text}); err != nil {
			return err
		}
	}
	return c.connection.SendAudio(c.ctx, job.segment, pcm)
}

// logTurnTiming writes one line per turn that reaches audio, with the durations
// between its milestones and never any user or assistant text.
func (c *controller) logTurnTiming(turn uint32, audioAt time.Time) {
	timing := c.turnTimings[turn]
	if timing == nil {
		return
	}
	delete(c.turnTimings, turn)
	reply := timing.firstReply.Sub(timing.submitted).Milliseconds()
	phrase := timing.firstPhrase.Sub(timing.firstReply).Milliseconds()
	audio := audioAt.Sub(timing.firstPhrase).Milliseconds()
	if timing.speechEnded.IsZero() {
		log.Printf("turn %d: submit_to_reply=%dms reply_to_phrase=%dms phrase_to_audio=%dms", turn, reply, phrase, audio)
		return
	}
	speech := timing.submitted.Sub(timing.speechEnded).Milliseconds()
	log.Printf("turn %d: speech_to_submit=%dms submit_to_reply=%dms reply_to_phrase=%dms phrase_to_audio=%dms", turn, speech, reply, phrase, audio)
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
	if err != nil {
		// Speaking the rest of a reply with a gap in it would mislead.
		if reply := c.replies[job.turn]; reply != nil {
			reply.muted, reply.unspoken = true, ""
		}
		c.phrases = slices.DeleteFunc(c.phrases, func(p phrase) bool { return p.turn == job.turn })
		if failErr := c.fail(protocol.Synthesizer, "Speech output failed. The reply is shown as text.", err); failErr != nil {
			return failErr
		}
	}
	return c.finishSpokenTurns()
}
