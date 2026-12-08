// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// The IDs contain letters, so tests can change their case.
const (
	companyQ = "a1111111-1111-4111-8111-111111111111"
	dietQ    = "b2222222-2222-4222-8222-222222222222"
	topicsQ  = "c3333333-3333-4333-8333-333333333333"
)

// newFormFake is the test event with one question of each supported type.
func newFormFake() *fakeCvent {
	fake := newFake()
	fake.questions = []cvent.Question{
		{ID: companyQ, Text: "Company", Type: "OpenEndedTextOneLine", Tag: "required", ChoicesNotFound: true},
		{ID: dietQ, Code: "DIET", Text: "Dietary needs", Type: "SingleChoice", Choices: []cvent.Choice{
			{ID: "c-veg", Text: "Vegetarian"}, {ID: "c-none", Text: "None"}, {Text: "Other"},
		}},
		{ID: topicsQ, Text: "Topics", Type: "MultiChoice", Choices: []cvent.Choice{
			{ID: "c-ai", Text: "AI"}, {ID: "c-k8s", Text: "Kubernetes"},
		}},
	}
	return fake
}

func TestFormIsReadFromCventOnEveryOpen(t *testing.T) {
	fake := newFormFake()
	tickets := newTickets(t, true, fake)

	first, err := tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, cventEventID, first.CventEventID)
	assert.Equal(t, fake.questions, first.Questions, "questions are returned as read, in Cvent's order")
	require.Len(t, first.Tickets, 1)

	// A question edit produces no webhook, so nothing but a fresh read can see it.
	fake.questions[1].Choices[0].Text = "Vegan"

	second, err := tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, "Vegan", second.Questions[1].Choices[0].Text)
	assert.NotEqual(t, first.Revision, second.Revision)
	assert.EqualValues(t, 10, fake.reads.Load(), "each open reads all five resources")
}

func TestConcurrentFormOpensShareOneReadButNothingIsKept(t *testing.T) {
	fake := newFormFake()
	fake.block = make(chan struct{})
	tickets := newTickets(t, true, fake)

	const opens = 5
	forms := make([]*Form, opens)
	errs := make([]error, opens)
	var wg sync.WaitGroup
	for i := range opens {
		wg.Go(func() { forms[i], errs[i] = tickets.Form(context.Background(), eventUID) })
	}
	require.Eventually(t, func() bool { return fake.reads.Load() == 5 }, time.Second, time.Millisecond)
	time.Sleep(100 * time.Millisecond) // let every open join the read in flight

	// A submission check is never served by a read that began before it.
	var selErr error
	wg.Go(func() { _, selErr = tickets.CheckSelection(context.Background(), eventUID, attendeeType, itemID) })
	require.Eventually(t, func() bool { return fake.reads.Load() == 10 }, time.Second, time.Millisecond)

	close(fake.block)
	wg.Wait()
	require.NoError(t, selErr)
	for i := range opens {
		require.NoError(t, errs[i])
		assert.Equal(t, forms[0].Revision, forms[i].Revision)
	}
	assert.EqualValues(t, 10, fake.reads.Load(), "one shared form read and one submission read")

	_, err := tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)
	assert.EqualValues(t, 15, fake.reads.Load(), "the next open reads Cvent again")
}

func TestFormOpenGivingUpDoesNotFailOthersSharingTheRead(t *testing.T) {
	fake := newFormFake()
	fake.block = make(chan struct{})
	tickets := newTickets(t, true, fake)
	reader := sdkmetric.NewManualReader()
	tickets.metrics = newMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var secondErr error
	first := make(chan error, 1)
	wg.Go(func() { _, err := tickets.Form(ctx, eventUID); first <- err })
	require.Eventually(t, func() bool { return fake.reads.Load() == 5 }, time.Second, time.Millisecond)
	wg.Go(func() { _, secondErr = tickets.Form(context.Background(), eventUID) })
	time.Sleep(100 * time.Millisecond)

	cancel()
	firstErr := <-first // returns while the shared read is still blocked
	close(fake.block)
	wg.Wait()

	var upstream *UpstreamError
	assert.True(t, errors.As(firstErr, &upstream), "the caller that gave up gets a retryable error")
	assert.NoError(t, secondErr)
	assert.EqualValues(t, 5, fake.reads.Load())
	assert.Equal(t, map[attribute.Distinct]int64{attrs(attribute.String("operation", opFormOpen)): 2},
		collected(t, reader)[MetricCventCalls], "one point per open: the read's own, recorded when it ends, and the joiner's")
}

func TestFormReadIsCancelledOnceEveryCallerGivesUp(t *testing.T) {
	fake := newFormFake()
	fake.block = make(chan struct{})
	tickets := newTickets(t, true, fake)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := tickets.Form(ctx, eventUID); done <- err }()
	require.Eventually(t, func() bool { return fake.reads.Load() == 5 }, time.Second, time.Millisecond)

	cancel()
	require.Error(t, <-done)
	require.Eventually(t, func() bool { return fake.cancelled.Load() == 1 }, time.Second, time.Millisecond,
		"the abandoned read stops reading Cvent")

	close(fake.block)
	_, err := tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)
	assert.EqualValues(t, 10, fake.reads.Load(), "the next open starts a new read instead of joining the cancelled one")
}

func TestSharedFormReadHasItsOwnDeadline(t *testing.T) {
	fake := newFormFake()
	fake.block = make(chan struct{})
	defer close(fake.block)
	tickets := newTickets(t, true, fake)
	tickets.readTimeout = 50 * time.Millisecond

	_, err := tickets.Form(context.Background(), eventUID)

	var upstream *UpstreamError
	require.True(t, errors.As(err, &upstream), "a retryable upstream error, got %v", err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.EqualValues(t, 1, fake.cancelled.Load())
}

func TestFormFailsWhenQuestionsCannotBeReadCompletely(t *testing.T) {
	for name, change := range map[string]func(*fakeCvent){
		"failed read": func(f *fakeCvent) {
			f.questionsErr = &cvent.Error{Reason: cvent.ReasonBadResponse}
		},
		"question listed twice": func(f *fakeCvent) {
			dup := f.questions[0]
			dup.ID = strings.ToUpper(dup.ID)
			f.questions = append(f.questions, dup)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFormFake()
			change(fake)

			form, err := newTickets(t, true, fake).Form(context.Background(), eventUID)

			var upstream *UpstreamError
			assert.True(t, errors.As(err, &upstream), "a retryable upstream error, got %v", err)
			assert.Nil(t, form, "no partial form")
		})
	}
}

func TestRevisionIsStableAcrossOrderAndIDCase(t *testing.T) {
	questions := newFormFake().questions
	base := Revision(questions, nil, nil)

	reordered := []cvent.Question{questions[2], questions[0], questions[1]}
	reordered[2].Choices = []cvent.Choice{questions[1].Choices[2], questions[1].Choices[0], questions[1].Choices[1]}
	reordered[1].ID = strings.ToUpper(questions[0].ID)
	reordered[2].Choices[1].ID = strings.ToUpper(questions[1].Choices[0].ID)
	require.NotEqual(t, questions[0].ID, reordered[1].ID, "the question ID case really changed")
	require.NotEqual(t, questions[1].Choices[0].ID, reordered[2].Choices[1].ID, "the choice ID case really changed")

	assert.Equal(t, base, Revision(reordered, nil, nil))
	assert.Equal(t, base, Revision(newFormFake().questions, nil, nil), "same data, same revision")
	assert.NotContains(t, base, "Company", "the revision is an opaque digest")
}

func TestRevisionChangesWithAnyFetchedQuestionData(t *testing.T) {
	base := Revision(newFormFake().questions, nil, nil)
	changes := map[string]func(qs []cvent.Question) []cvent.Question{
		"question text":    func(qs []cvent.Question) []cvent.Question { qs[0].Text = "Employer"; return qs },
		"question type":    func(qs []cvent.Question) []cvent.Question { qs[1].Type = "MultiChoice"; return qs },
		"question tag":     func(qs []cvent.Question) []cvent.Question { qs[0].Tag = ""; return qs },
		"question code":    func(qs []cvent.Question) []cvent.Question { qs[1].Code = "FOOD"; return qs },
		"choice text":      func(qs []cvent.Question) []cvent.Question { qs[2].Choices[1].Text = "K8s"; return qs },
		"choice id":        func(qs []cvent.Question) []cvent.Question { qs[2].Choices[1].ID = "c-other"; return qs },
		"choices not read": func(qs []cvent.Question) []cvent.Question { qs[0].ChoicesNotFound = false; return qs },
		"choice added": func(qs []cvent.Question) []cvent.Question {
			qs[2].Choices = append(qs[2].Choices, cvent.Choice{ID: "c-sec", Text: "Security"})
			return qs
		},
		"question removed": func(qs []cvent.Question) []cvent.Question { return qs[:2] },
		"question added": func(qs []cvent.Question) []cvent.Question {
			return append(qs, cvent.Question{ID: "44444444-4444-4444-8444-444444444444", Text: "Title", Type: "OpenEndedTextOneLine"})
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			assert.NotEqual(t, base, Revision(change(newFormFake().questions), nil, nil))
		})
	}
}

func validSubmission(t *testing.T, tickets *Tickets) Submission {
	t.Helper()
	form, err := tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)
	return Submission{
		RegistrationTypeID: attendeeType,
		AdmissionItemID:    itemID,
		FormRevision:       form.Revision,
		Answers: []cvent.Answer{
			{QuestionID: strings.ToUpper(companyQ), Values: []string{"The Linux Foundation"}},
			{QuestionID: dietQ, Values: []string{"Other"}},
			{QuestionID: topicsQ, Values: []string{"Kubernetes", "AI"}},
		},
	}
}

func TestSubmissionReturnsAnswersForCvent(t *testing.T) {
	tickets := newTickets(t, true, newFormFake())

	sel, answers, err := tickets.CheckSubmission(context.Background(), eventUID, validSubmission(t, tickets))

	require.NoError(t, err)
	assert.Equal(t, attendeeType, sel.Ticket.RegistrationTypeID)
	assert.Equal(t, []cvent.Answer{
		{QuestionID: companyQ, Values: []string{"The Linux Foundation"}},
		{QuestionID: dietQ, Values: []string{"Other"}},
		{QuestionID: topicsQ, Values: []string{"Kubernetes", "AI"}},
	}, answers, "Cvent's question IDs, and choice answers as choice text")
}

// Cvent's API does not say which questions are required, so only the event's
// configuration makes one required: not a tag, not the question's wording.
func TestMissingAnswersAreNotRejectedOnGuessedRequiredness(t *testing.T) {
	fake := newFormFake()
	fake.questions[1].Text = "Dietary needs (required)"
	tickets := newTickets(t, true, fake)
	sub := validSubmission(t, tickets)
	sub.Answers = nil

	_, answers, err := tickets.CheckSubmission(context.Background(), eventUID, sub)

	require.NoError(t, err, "the required tag and question text are not rule sources")
	assert.Empty(t, answers)
}

// requiredQuestions uses the lf-standard template with two of its slots
// mapped and two not required, plus an event-specific text question.
const requiredQuestions = `{"template": "lf-standard",
	"slots": {"industry": "` + dietQ + `", "areas_of_interest": "` + topicsQ + `"},
	"not_required": ["job_function", "shirt_size"],
	"required": ["` + companyQ + `"]}`

func TestFormMarksTheConfiguredRequiredQuestions(t *testing.T) {
	fake := newFormFake()
	fake.questions = append(fake.questions, cvent.Question{ID: "d4444444-4444-4444-8444-444444444444",
		Text: "Shirt size", Type: "OpenEndedTextOneLine", ChoicesNotFound: true})
	tickets := newTicketsRequiring(t, true, fake, requiredQuestions)

	form, err := tickets.Form(context.Background(), eventUID)

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{dietQ, topicsQ, companyQ}, form.Required,
		"template slots that are not opted out, and the event's own; nothing else")
}

func TestMissingRequiredAnswerIsRefusedNamingTheQuestion(t *testing.T) {
	for _, missing := range []string{companyQ, dietQ, topicsQ} {
		t.Run(missing, func(t *testing.T) {
			tickets := newTicketsRequiring(t, true, newFormFake(), requiredQuestions)
			sub := validSubmission(t, tickets)
			sub.Answers = slices.DeleteFunc(sub.Answers, func(a cvent.Answer) bool { return cvent.SameID(a.QuestionID, missing) })

			_, _, err := tickets.CheckSubmission(context.Background(), eventUID, sub)

			var invalidErr *InvalidRequestError
			require.ErrorAs(t, err, &invalidErr)
			assert.Equal(t, "question "+missing+" is required", invalidErr.Message, "names the ID only, never a value")
		})
	}
}

func TestRequiredQuestionIDsMatchInAnyLetterCase(t *testing.T) {
	upper := `{"required": ["` + strings.ToUpper(companyQ) + `"]}`
	tickets := newTicketsRequiring(t, true, newFormFake(), upper)

	form, err := tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, []string{companyQ}, form.Required, "as Cvent spells the ID")

	_, _, err = tickets.CheckSubmission(context.Background(), eventUID, validSubmission(t, tickets))
	require.NoError(t, err)
}

func TestFormThatDriftedFromTheConfigurationIsUnavailable(t *testing.T) {
	for name, drift := range map[string]func(*fakeCvent){
		"required question removed": func(f *fakeCvent) { f.questions = f.questions[1:] },
		"template slot now an unsupported type": func(f *fakeCvent) {
			f.questions[2] = cvent.Question{ID: topicsQ, Text: "Topics", Type: "FileUpload", ChoicesNotFound: true}
		},
		"template slot no longer a choice question": func(f *fakeCvent) {
			f.questions[2] = cvent.Question{ID: topicsQ, Text: "Topics", Type: "OpenEndedTextOneLine", ChoicesNotFound: true}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFormFake()
			drift(fake)
			tickets := newTicketsRequiring(t, true, fake, requiredQuestions)

			_, err := tickets.Form(context.Background(), eventUID)
			assert.Equal(t, ReasonFormConfigMismatch, reason(t, err), "the form is not offered")

			_, err = tickets.CheckSelection(context.Background(), eventUID, attendeeType, itemID)
			assert.Equal(t, ReasonFormConfigMismatch, reason(t, err), "nor is a submission taken")
		})
	}
}

func TestRevisionCoversTheRequiredQuestions(t *testing.T) {
	questions := newFormFake().questions
	base := Revision(questions, []string{companyQ, dietQ}, nil)

	assert.Equal(t, base, Revision(questions, []string{strings.ToUpper(dietQ), companyQ}, nil), "order and case do not matter")
	assert.NotEqual(t, base, Revision(questions, []string{companyQ}, nil))
	assert.NotEqual(t, Revision(questions, nil, nil), Revision(questions, []string{companyQ}, nil))
}

func TestConfigurationOnlyChangeReportsAChangedForm(t *testing.T) {
	fake := newFormFake()
	sub := validSubmission(t, newTickets(t, true, fake))
	sub.Answers = sub.Answers[1:]

	_, _, err := newTicketsRequiring(t, true, fake, requiredQuestions).CheckSubmission(context.Background(), eventUID, sub)

	assert.ErrorIs(t, err, ErrFormChanged, "the form the person filled in did not mark the question required")
}

func TestSubmissionMadeBeforeDriftGetsTheFallbackNotAReload(t *testing.T) {
	fake := newFormFake()
	tickets := newTicketsRequiring(t, true, fake, requiredQuestions)
	sub := validSubmission(t, tickets)
	fake.questions = fake.questions[1:]

	_, _, err := tickets.CheckSubmission(context.Background(), eventUID, sub)

	assert.Equal(t, ReasonFormConfigMismatch, reason(t, err), "reloading the form could not help")
}

func TestCommentBoxQuestionIsOfferedAndTakesOneValue(t *testing.T) {
	const commentQ = "e5555555-5555-4555-8555-555555555555"
	fake := newFormFake()
	fake.questions = append(fake.questions, cvent.Question{ID: commentQ, Text: "Why can't you attend?",
		Type: "OpenEndedTextCommentBox", ChoicesNotFound: true})
	tickets := newTickets(t, true, fake)
	sub := validSubmission(t, tickets)

	sub.Answers = append(sub.Answers, cvent.Answer{QuestionID: commentQ, Values: []string{"Line one\nLine two"}})
	_, answers, err := tickets.CheckSubmission(context.Background(), eventUID, sub)
	require.NoError(t, err, "a comment box is free text, like a one-line question")
	assert.Contains(t, answers, cvent.Answer{QuestionID: commentQ, Values: []string{"Line one\nLine two"}})

	sub.Answers[len(sub.Answers)-1].Values = []string{"one", "two"}
	_, _, err = tickets.CheckSubmission(context.Background(), eventUID, sub)
	var invalidErr *InvalidRequestError
	require.ErrorAs(t, err, &invalidErr)
	assert.Contains(t, invalidErr.Message, "exactly one value")
}

func TestChangedFormIsRejectedBeforeAnyWrite(t *testing.T) {
	fake := newFormFake()
	tickets := newTickets(t, true, fake)
	sub := validSubmission(t, tickets)

	fake.questions[2].Choices = fake.questions[2].Choices[:1] // a choice was removed after the form was opened

	_, answers, err := tickets.CheckSubmission(context.Background(), eventUID, sub)

	assert.ErrorIs(t, err, ErrFormChanged)
	assert.Nil(t, answers)
}

func TestFormChangesThatBlockRegistrationStillReportFormChanged(t *testing.T) {
	for name, change := range map[string]func(*fakeCvent){
		"question became unsupported": func(f *fakeCvent) { f.questions[0].Type = "FileUpload" },
		"choices removed":             func(f *fakeCvent) { f.questions[2].Choices = nil },
		"unsupported question added": func(f *fakeCvent) {
			f.questions = append(f.questions, cvent.Question{ID: "d4444444-4444-4444-8444-444444444444", Text: "CV", Type: "FileUpload"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFormFake()
			tickets := newTickets(t, true, fake)
			sub := validSubmission(t, tickets)
			change(fake)

			_, _, err := tickets.CheckSubmission(context.Background(), eventUID, sub)

			assert.ErrorIs(t, err, ErrFormChanged, "the client reloads and then sees the form is unavailable")
		})
	}
}

func TestInvalidAnswersAreRejected(t *testing.T) {
	long := strings.Repeat("x", maxAnswerValueLength+1)
	tests := map[string]struct {
		answers []cvent.Answer
		// readsCvent is false for checks that need no Cvent data.
		readsCvent bool
	}{
		"question ID not an ID":       {answers: []cvent.Answer{{QuestionID: "q1", Values: []string{"x"}}}},
		"question answered twice":     {answers: []cvent.Answer{{QuestionID: companyQ, Values: []string{"a"}}, {QuestionID: strings.ToUpper(companyQ), Values: []string{"b"}}}},
		"no values":                   {answers: []cvent.Answer{{QuestionID: companyQ}}},
		"blank value":                 {answers: []cvent.Answer{{QuestionID: companyQ, Values: []string{"  "}}}},
		"value too long":              {answers: []cvent.Answer{{QuestionID: companyQ, Values: []string{long}}}},
		"invalid UTF-8":               {answers: []cvent.Answer{{QuestionID: companyQ, Values: []string{"\xff"}}}},
		"question of another event":   {answers: []cvent.Answer{{QuestionID: "44444444-4444-4444-8444-444444444444", Values: []string{"x"}}}, readsCvent: true},
		"two values for text":         {answers: []cvent.Answer{{QuestionID: companyQ, Values: []string{"a", "b"}}}, readsCvent: true},
		"two values for single":       {answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{"None", "Other"}}}, readsCvent: true},
		"unknown choice":              {answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{"Vegan"}}}, readsCvent: true},
		"choice ID instead of text":   {answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{"c-veg"}}}, readsCvent: true},
		"choice text in another case": {answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{"vegetarian"}}}, readsCvent: true},
		"repeated multi choice":       {answers: []cvent.Answer{{QuestionID: topicsQ, Values: []string{"AI", "AI"}}}, readsCvent: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fake := newFormFake()
			tickets := newTickets(t, true, fake)
			sub := validSubmission(t, tickets)
			fake.reads.Store(0)
			sub.Answers = tt.answers

			_, answers, err := tickets.CheckSubmission(context.Background(), eventUID, sub)

			var invalidErr *InvalidRequestError
			require.True(t, errors.As(err, &invalidErr), "want InvalidRequestError, got %v", err)
			assert.Nil(t, answers)
			assert.NotContains(t, err.Error(), "Vegan", "answer values are never echoed")
			if !tt.readsCvent {
				assert.Zero(t, fake.reads.Load(), "shape errors are found before reading Cvent")
			}
		})
	}
}

func TestSubmissionNeedsARevision(t *testing.T) {
	fake := newFormFake()
	tickets := newTickets(t, true, fake)
	sub := validSubmission(t, tickets)
	sub.FormRevision = ""

	_, _, err := tickets.CheckSubmission(context.Background(), eventUID, sub)

	var invalidErr *InvalidRequestError
	assert.True(t, errors.As(err, &invalidErr))
}

func TestSubmissionRechecksTheTicket(t *testing.T) {
	fake := newFormFake()
	tickets := newTickets(t, true, fake)
	sub := validSubmission(t, tickets)

	fake.types[1].OpenForRegistration = false

	_, _, err := tickets.CheckSubmission(context.Background(), eventUID, sub)

	assert.Equal(t, ReasonTicketClosed, reason(t, err))
}
