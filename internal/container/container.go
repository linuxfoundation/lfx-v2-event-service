// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package container provides dependency injection for the application.
package container

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/companycodes"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/confirmation"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/indexing"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/member"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/nats"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/project"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/snowflake"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/website"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/webhook"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Container holds all application dependencies.
type Container struct {
	Config *config.Config
	Auth   *auth.JWTAuth
	NATS   *nats.Client
	// Cvent is set whenever Cvent's credentials are configured: it also
	// serves reads of people's registrations. Tickets is nil unless native
	// registration is enabled. Attempts is also set while it is off but
	// Cvent and the state are configured, for reconciliation.
	Cvent    cvent.API
	Tickets  *registration.Tickets
	Attempts *attempts.Store
	// Registrar runs the background work: reconciliation and contact checks,
	// on its own Cvent client. It is set while native registration is on, and
	// while it is off but Cvent and the state are configured.
	Registrar *registration.Registrar
	// WebhookWorker does the queued Cvent webhook work with Registrar. It is
	// set while webhooks are on and Registrar is set.
	WebhookWorker *webhook.Worker
	// IndexPublisher publishes registrations to the LFX index and FGA. It is
	// set while index publishing is on and the registration state is open.
	IndexPublisher *indexing.Publisher
	// CompanyCodes counts company codes' uses, and CodePublisher publishes
	// them to the index. Both are set while company codes are on (#145).
	CompanyCodes  *companycodes.Codes
	CodePublisher *companycodes.Publisher
	// EmailSender sends the LFX confirmation emails of registrations made
	// here (#17). It is nil while they are off.
	EmailSender *confirmation.Sender
	// EventMap reads the platform's LFX to Cvent event mapping from
	// Snowflake. It is nil while Snowflake is not configured.
	EventMap *registration.EventMap
	// Resolver finds served events, and reads configured events' details in
	// the background.
	Resolver *registration.Resolver
	// ReadEventList says the resolver also reads the Cvent event list in the
	// background, for company codes on events not configured.
	ReadEventList bool

	Service svc.Service

	// quotaGate follows the shared Cvent quota pause until Close.
	quotaGate *attempts.QuotaGate
}

// NewContainer creates and wires all application dependencies.
func NewContainer(ctx context.Context, cfg *config.Config) (*Container, error) {
	slog.InfoContext(ctx, "initializing dependency container",
		"registration_enabled", cfg.Registrations.Enabled(),
		"cvent", cfg.Cvent,
		"state", cfg.State,
		"webhook", cfg.Webhook,
		"index_publishing", cfg.IndexPublishing,
		"registration_discounts", cfg.RegistrationDiscounts,
		"company_codes", cfg.CompanyCodes,
		"registration_cancel", cfg.RegistrationCancel,
		"registration_edit", cfg.RegistrationEdit,
		"form_reuse", cfg.FormReuse,
		"confirmation_email", cfg.ConfirmationEmail.Enabled,
		"snowflake", cfg.Snowflake,
	)

	jwtAuth, err := auth.NewJWTAuth(cfg.JWT)
	if err != nil {
		return nil, err
	}

	enabled := cfg.Registrations.Enabled()
	// Attempts already recorded are reconciled while native registration is
	// switched off, as long as Cvent and the state are configured.
	recovery := enabled || cfg.RecoveryConfigured()

	natsClient, err := nats.NewClient(ctx, cfg.NATS)
	if err != nil {
		return nil, err
	}

	var attemptStore *attempts.Store
	if recovery {
		attemptStore, err = openAttempts(ctx, natsClient, cfg.State, cfg.ConfirmationEmail.Enabled)
		if recovery, err = stateOpened(err, enabled); err != nil {
			_ = natsClient.Close()
			return nil, err
		}
		if !recovery {
			slog.InfoContext(ctx, "no registration state bucket; nothing to reconcile")
		}
	}

	// Every client of every replica stops calling Cvent once its daily
	// quota is exhausted: the pause is shared through the state bucket.
	var gate cvent.QuotaGate = &cvent.LocalQuotaGate{}
	var sharedGate *attempts.QuotaGate
	if attemptStore != nil {
		if sharedGate, err = attemptStore.QuotaGate(ctx); err != nil {
			_ = natsClient.Close()
			return nil, err
		}
		gate = sharedGate
	}
	fail := func(err error) (*Container, error) {
		if sharedGate != nil {
			sharedGate.Stop()
		}
		_ = natsClient.Close()
		return nil, err
	}

	var cventClient, backgroundClient cvent.API
	var tickets, backgroundTickets *registration.Tickets
	var lookup *registration.Lookup
	reads := registrationReads(cfg)
	if enabled || reads {
		cventClient, err = newCventClient(cfg.Cvent, cfg.Cvent.RequestsPerSecond, gate)
		if err != nil {
			return fail(err)
		}
	}
	if reads {
		lookup = registration.NewLookup(cfg.Registrations, cventClient)
	}
	if enabled {
		tickets = registration.NewTickets(cfg.Registrations, cventClient)
		if attemptStore != nil {
			// Form opens and submissions on every replica reuse a recent
			// form read, kept in the state bucket.
			tickets.WithFormReuse(attemptStore, cfg.FormReuse)
		}
		if cfg.RegistrationDiscounts {
			tickets.WithDiscounts(cventClient)
		}
	}
	if recovery {
		// Background reads have their own, slower pace, so they cannot
		// crowd out the requests of people registering.
		backgroundClient, err = newCventClient(cfg.Cvent, cfg.Cvent.BackgroundRequestsPerSecond, gate)
		if err != nil {
			return fail(err)
		}
		backgroundTickets = registration.NewTickets(cfg.Registrations, backgroundClient)
	}

	// A nil pointer in an interface would look like a configured reader.
	var forms service.Forms
	var registrar service.Registrar
	var prefiller service.Prefiller
	var background, apiRegistrar *registration.Registrar
	if enabled {
		forms = tickets
		// It reads new registrations back within their request, so it
		// follows the Cvent client's quota pause, which an operator can lift.
		apiRegistrar = registration.NewRegistrar(tickets, cventClient, attemptStore,
			registration.WithProfiles(profile.NewReader(natsClient.Conn())), registration.WithQuotaGate(gate))
		registrar, prefiller = apiRegistrar, apiRegistrar
	}
	if recovery {
		opts := []registration.Option{registration.WithQuotaGate(gate)}
		if cfg.Webhook.Enabled() {
			// The daily sync is the fallback for webhooks Cvent did not send,
			// so it runs where webhooks are on.
			opts = append(opts, registration.WithCventSync(backgroundClient, attemptStore))
		}
		background = registration.NewRegistrar(backgroundTickets, backgroundClient, attemptStore, opts...)
	}

	svcImpl := service.NewService(jwtAuth, forms, registrar, natsClient.Ready)
	svcImpl.WithEventConfig(cfg.Registrations)
	svcImpl.WithAudience(cfg.Registrations)
	svcImpl.WithRegistrars(cfg.Registrations)
	if enabled {
		// Registering someone else finds their account by email.
		svcImpl.WithDirectory(profile.NewReader(natsClient.Conn()))
	}
	if uids := cfg.Registrations.RestrictedWithNoOneAllowed(); len(uids) > 0 {
		slog.WarnContext(ctx, "restricted events admit no one: REGISTRATION_ALLOWED_PRINCIPALS is empty", "event_uids", uids)
	}
	for _, uid := range cfg.Registrations.AskingEveryQuestion() {
		slog.WarnContext(ctx, "registration form asks every Cvent question, including ones Cvent's own form does not: "+
			"set questions.shown", "event_uid", uid)
	}
	// Link codes are read with the client of API requests; without one,
	// only configured Cvent event IDs and keys are resolved. The event list,
	// several requests, is read with the background client when there is
	// one, so it cannot crowd out people registering.
	resolver := registration.NewResolver(cfg.Registrations, cventClient)
	if backgroundClient != nil {
		resolver.ListWith(backgroundClient)
		resolver.ReadDetailsWith(backgroundClient)
		resolver.ReadPublicWith(backgroundClient, project.NewReader(natsClient.Conn()))
	}
	// The platform's event table names the LFX event ID of a Cvent event
	// not served here, so the client can link to its LFX page. Such an
	// event is only found in the Cvent event list, so without Cvent the
	// table is not read.
	var eventMap *registration.EventMap
	switch {
	case cfg.SnowflakeProblem != nil:
		slog.WarnContext(ctx, "snowflake settings are invalid: the event map is off", log.ErrKey, cfg.SnowflakeProblem)
	case cfg.Snowflake.Enabled() && cventClient == nil:
		slog.WarnContext(ctx, "snowflake is configured but Cvent is not: the event map is not read")
	case cfg.Snowflake.Enabled():
		sf := cfg.Snowflake
		client, err := snowflake.New(snowflake.Config{Account: sf.Account, User: sf.User, Role: sf.Role,
			Warehouse: sf.Warehouse, PrivateKey: sf.PrivateKey, Timeout: constants.DefaultSnowflakeTimeout})
		if err != nil {
			return fail(err)
		}
		eventMap = resolver.MapEvents(snowflake.NewEventTable(client))
	}
	// Every open event of the account has a public page when its LFX event is
	// known, from the event map, and the event list is read in the background.
	publicPages := eventMap != nil && backgroundClient != nil
	if publicPages {
		resolver.ServeEveryEvent(project.NewReader(natsClient.Conn()))
		switch u := cfg.WebsiteEventsURL; {
		case strings.HasPrefix(u, "https://"):
			resolver.ReadWebsiteWith(website.NewClient(u))
			if !cfg.WebsiteEventLogos {
				resolver.HideWebsiteLogos()
			}
			if !cfg.WebsiteDescriptions {
				resolver.WithoutWebsiteDescriptions()
			}
		case u != "":
			slog.WarnContext(ctx, "website events are off: "+constants.EnvWebsiteEventsURL+" must be an https URL")
		}
	}
	svcImpl.WithEventResolver(resolver)
	svcImpl.WithEventDetails(resolver)
	svcImpl.WithPublicEvents(resolver)
	if lookup != nil {
		svcImpl.WithRegistrations(lookup)
		switch {
		case apiRegistrar != nil:
			svcImpl.WithRegistrationUIDs(apiRegistrar)
		case background != nil:
			// Native registration is off, but an attempt may still wait on its
			// discount: Cvent's full-price Accepted is not shown as confirmed.
			svcImpl.WithRegistrationUIDs(background.UnsettledOnly())
		}
	}
	if prefiller != nil {
		svcImpl.WithPrefill(prefiller)
	}
	switch {
	case cfg.RegistrationDiscounts && apiRegistrar != nil:
		svcImpl.WithDiscounts(apiRegistrar)
	case cfg.RegistrationDiscounts:
		slog.WarnContext(ctx, "discount codes are on but native registration is off; they stay off")
	}
	var codes *companycodes.Codes
	var codePublisher *companycodes.Publisher
	readEventList := publicPages
	switch {
	case cfg.CompanyCodes && apiRegistrar != nil:
		// A missing bucket stops startup, like a missing state bucket.
		store, err := openCompanyCodes(ctx, natsClient, cfg)
		if err != nil {
			return fail(err)
		}
		api := companycodes.New(store, cfg.Registrations, cventClient)
		// An event not configured is found in the platform's event table and
		// the Cvent event list, which is then read in the background too.
		if eventMap != nil {
			api.WithPlatformEvents(resolver)
			readEventList = true
		}
		svcImpl.WithCompanyCodes(api)
		if cfg.CompanyCodesRegisterBaseURL == "" {
			slog.WarnContext(ctx, "company code sharing is off: no registration site is configured")
		}
		e := cfg.ConfirmationEmail
		sharing := companycodes.NewSharing(api, member.NewReader(natsClient.Conn()),
			confirmation.NewNATSMailer(natsClient.Conn()), companycodes.ShareConfig{
				From: e.From, FromName: e.FromName, ReplyTo: e.ReplyTo,
				RegisterBaseURL: cfg.CompanyCodesRegisterBaseURL,
			})
		people := profile.NewReader(natsClient.Conn())
		svcImpl.WithCompanyCodeSharing(sharing, people).WithRedemptions(api)
		// Uses are counted on the background client's slower pace.
		codes = companycodes.New(store, cfg.Registrations, backgroundClient)
		if attemptStore != nil {
			codes.WithRegistrationStates(registrationStates{attemptStore})
		}
		codePublisher = companycodes.NewPublisher(store, indexing.NATSSender(natsClient.Conn()))
	case cfg.CompanyCodes:
		slog.WarnContext(ctx, "company codes are on but native registration is off; they stay off")
	}
	if apiRegistrar != nil && (cfg.RegistrationDiscounts || cfg.CompanyCodes) {
		if scopes, ok := cventClient.(interface {
			GrantedScopes(ctx context.Context) ([]string, bool, error)
		}); ok {
			warnDiscountScopes(ctx, scopes)
		}
	}
	switch {
	case cfg.RegistrationCancel && apiRegistrar != nil:
		svcImpl.WithCancellation(apiRegistrar)
	case cfg.RegistrationCancel:
		slog.WarnContext(ctx, "registration cancellation is on but native registration is off; it stays off")
	}
	switch {
	case cfg.RegistrationEdit && apiRegistrar != nil:
		svcImpl.WithEditing(apiRegistrar)
	case cfg.RegistrationEdit:
		slog.WarnContext(ctx, "registration editing is on but native registration is off; it stays off")
	}
	var worker *webhook.Worker
	if cfg.Webhook.Enabled() {
		// A missing stream stops startup, like a missing state bucket: the
		// Helm chart provisions it, and Cvent does not resend a message
		// that could not be queued.
		queue, err := openWebhookQueue(ctx, natsClient, cfg.Webhook.Stream)
		if err != nil {
			return fail(err)
		}
		svcImpl.WithWebhooks(webhook.NewReceiver(cfg.Webhook.Token, queue))
		if background != nil {
			worker = webhook.NewWorker(queue, background)
		} else {
			// Queued work waits in the stream until reconciliation runs.
			slog.WarnContext(ctx, "cvent webhooks are queued but not processed: "+
				"Cvent or the registration state is not configured")
		}
	}

	var publisher *indexing.Publisher
	if cfg.IndexPublishing {
		if attemptStore != nil {
			publisher = indexing.New(attemptStore, indexing.NATSSender(natsClient.Conn()))
		} else {
			// Marks wait in the state; nothing is published until it opens.
			slog.WarnContext(ctx, "index publishing is on but the registration state is not open: nothing is published")
		}
	}

	var emails *confirmation.Sender
	if cfg.ConfirmationEmail.Enabled {
		if attemptStore != nil && backgroundClient != nil {
			c := cfg.ConfirmationEmail
			emails = confirmation.New(attemptStore, backgroundClient, confirmation.NewNATSMailer(natsClient.Conn()),
				confirmation.Config{From: c.From, FromName: c.FromName, ReplyTo: c.ReplyTo, MyEventsURL: c.MyEventsURL},
				confirmation.WithPublicEvents(resolver))
		} else {
			slog.WarnContext(ctx, "confirmation emails are on but Cvent or the registration state is not configured: none is sent")
		}
	}

	slog.InfoContext(ctx, "dependency container initialized")
	return &Container{
		Config:         cfg,
		Auth:           jwtAuth,
		NATS:           natsClient,
		Cvent:          cventClient,
		Tickets:        tickets,
		Attempts:       attemptStore,
		Registrar:      background,
		WebhookWorker:  worker,
		IndexPublisher: publisher,
		CompanyCodes:   codes,
		CodePublisher:  codePublisher,
		EmailSender:    emails,
		EventMap:       eventMap,
		Resolver:       resolver,
		ReadEventList:  readEventList,
		Service:        svcImpl,
		quotaGate:      sharedGate,
	}, nil
}

// registrationReads reports whether people's registrations are read from
// Cvent, for My Events and the wallet pass. It needs Cvent, even with native
// registration off, and never runs with mock authentication: that accepts
// every request as one configured person, so anyone could read their
// registration and confirmation number.
func registrationReads(cfg *config.Config) bool {
	return cfg.Cvent.Configured() && cfg.JWT.MockLocalPrincipal == ""
}

// Close releases the resources held by the container.
func (c *Container) Close() error {
	if c.quotaGate != nil {
		c.quotaGate.Stop()
	}
	return c.NATS.Close()
}

func newCventClient(c config.CventConfig, requestsPerSecond float64, gate cvent.QuotaGate) (cvent.API, error) {
	return cvent.New(cvent.Config{
		BaseURL:           c.BaseURL,
		ClientID:          c.ClientID,
		ClientSecret:      c.ClientSecret,
		Timeout:           c.Timeout,
		RequestsPerSecond: requestsPerSecond,
		QuotaGate:         gate,
	})
}

// stateOpened decides what a failure to open the state bucket means: whether
// reconciliation can run, or an error that stops startup. A bucket that does
// not exist while registration is off means it was never on, so nothing was
// recorded. The Helm chart provisions the bucket while registration is on and
// keeps it after, so any other failure may be passing: the service does not
// start and is restarted, rather than running without recording or
// reconciling attempts.
func stateOpened(err error, enabled bool) (bool, error) {
	switch {
	case err == nil:
		return true, nil
	case !enabled && errors.Is(err, jetstream.ErrBucketNotFound):
		return false, nil
	}
	return false, err
}

func openWebhookQueue(ctx context.Context, natsClient *nats.Client, stream string) (*webhook.Queue, error) {
	return webhook.OpenQueue(ctx, natsClient.Conn(), stream)
}

func openCompanyCodes(ctx context.Context, natsClient *nats.Client, cfg *config.Config) (*companycodes.Store, error) {
	js, err := jetstream.New(natsClient.Conn())
	if err != nil {
		return nil, err
	}
	return companycodes.Open(ctx, js, cfg.CompanyCodesBucket, cfg.State.Key)
}

func openAttempts(ctx context.Context, natsClient *nats.Client, state config.StateConfig, emails bool) (*attempts.Store, error) {
	js, err := jetstream.New(natsClient.Conn())
	if err != nil {
		return nil, err
	}
	var opts []attempts.Option
	if emails {
		opts = append(opts, attempts.WithConfirmationEmails())
	}
	return attempts.Open(ctx, js, state.Bucket, state.Key, opts...)
}

// warnDiscountScopes warns, without waiting for it, when the Cvent app does
// not show the scopes discount codes need: the production app is assumed to
// lack them (lfx-self-serve#6555). A token response that names no scopes
// cannot be checked, which is said too. Nothing secret is logged: only scope
// names.
func warnDiscountScopes(ctx context.Context, client interface {
	GrantedScopes(ctx context.Context) ([]string, bool, error)
}) {
	required := cvent.RequiredDiscountScopes
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		granted, known, err := client.GrantedScopes(ctx)
		switch {
		case err != nil:
			slog.WarnContext(ctx, "discount or company codes are on; could not check the Cvent app's scopes",
				"required_scopes", required, "reason", cvent.ReasonOf(err))
		case !known:
			slog.WarnContext(ctx, "discount or company codes are on; Cvent's token response does not list scopes, so confirm "+
				"the Cvent app has them or those codes will fail", "required_scopes", required)
		default:
			if missing := cvent.MissingScopes(granted, required); len(missing) > 0 {
				slog.WarnContext(ctx, "the Cvent app lacks scopes discount or company codes need; "+
					"what needs them fails until they are added", "missing_scopes", missing)
			}
		}
	}()
}

// registrationStates answers company codes from the attempt store.
type registrationStates struct{ store *attempts.Store }

// RegistrationState implements companycodes.RegistrationStates.
func (r registrationStates) RegistrationState(ctx context.Context, uid string) (confirmed, over bool, err error) {
	a, err := r.store.Get(ctx, uid)
	if errors.Is(err, attempts.ErrNotFound) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	switch a.State {
	case attempts.StateConfirmed:
		return true, false, nil
	case attempts.StateRejected, attempts.StateCancelled:
		return false, true, nil
	}
	return false, false, nil
}
