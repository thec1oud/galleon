package galleon

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/thec1oud/galleon/coord"
	"github.com/thec1oud/galleon/errs"
	"github.com/thec1oud/galleon/op"
	"github.com/thec1oud/galleon/validate"
)

// Operation is one registered operation, with its pipeline prepared at boot.
type Operation struct {
	Desc   *op.Descriptor
	Module string
	Site   string
	// Invoke runs the whole pipeline for a call. Transports build the Call
	// and render what it returns.
	Invoke op.Invoker
	// Steps lists the pipeline's interceptors and stages, outermost first.
	Steps []string

	inType reflect.Type // *In
}

// Operations is every operation in the app. The kernel provides it, so
// transports can take it as a constructor parameter.
type Operations struct {
	all  []*Operation
	byID map[string]*Operation
}

// All returns every operation, in registration order.
func (o *Operations) All() []*Operation { return o.all }

// Lookup returns the operation with the given ID, or nil.
func (o *Operations) Lookup(id string) *Operation { return o.byID[id] }

// Call invokes the operation id in process with an already decoded input, a
// *In, through the whole pipeline. It is for tests and in-process callers;
// transports build their own Call.
func (o *Operations) Call(ctx context.Context, id string, in any) (any, error) {
	x := o.byID[id]
	if x == nil {
		return nil, errs.New(errs.NotFound, "galleon.unknown_operation", "no such operation")
	}
	if reflect.TypeOf(in) != x.inType || reflect.ValueOf(in).IsNil() {
		return nil, errs.New(errs.Internal, "galleon.wrong_input", fmt.Sprintf("operation %q takes a non-nil %v, not %T", id, x.inType, in))
	}
	return x.Invoke(ctx, &op.Call{Desc: x.Desc, Input: in, Request: &op.Request{Transport: "local"}})
}

type registeredOp struct {
	desc    op.Descriptor
	handler op.Handler
	module  string
	site    string
}

type stageImpl struct {
	prepare func(d *op.Descriptor) (op.Interceptor, error)
	module  string
	site    string
}

// Operation registers an operation and its handler, which must be a
// func(context.Context, *In) (*Out, error) matching the descriptor's types.
func (r *Registry) Operation(def op.Definition, handler any) {
	if def == nil || (reflect.ValueOf(def).Kind() == reflect.Pointer && reflect.ValueOf(def).IsNil()) {
		r.errorf("Operation: the definition is nil")
		return
	}
	d := def.Describe()
	bad := d.Check()
	var h op.Handler
	if len(bad) == 0 {
		if err := checkHandler(&d, handler); err != nil {
			bad = append(bad, fmt.Errorf("operation %q: %w", d.ID, err))
		} else if h, err = d.Adapt(handler); err != nil {
			bad = append(bad, fmt.Errorf("operation %q: %w", d.ID, err))
		} else if h == nil {
			bad = append(bad, fmt.Errorf("operation %q: the adapter returned a nil handler", d.ID))
		}
	}
	if !d.Generated && d.Input.Type != nil && len(bad) == 0 {
		builtin, err := validate.ForOperation(d.Input.Type)
		switch {
		case err != nil:
			bad = append(bad, fmt.Errorf("operation %q: %w", d.ID, err))
		case builtin != nil:
			custom := d.Shape
			d.Shape = builtin
			if custom != nil {
				d.Shape = func(ctx context.Context, in any) *op.ValidationError {
					return builtin(ctx, in).Merge(custom(ctx, in))
				}
			}
		}
	}
	for _, err := range bad {
		r.errorf("%v", err)
	}
	if len(bad) > 0 {
		return
	}
	if d.Policies.RateLimit != nil && !r.needsCounters {
		r.Needs(coord.CountersCap)
		r.needsCounters = true
	}
	r.app.ops = append(r.app.ops, registeredOp{desc: d, handler: h, module: r.module, site: callerSite(2)})
}

// checkHandler compares the handler with the descriptor's own types, so a
// hand-written descriptor whose adapter disagrees with its TypeInfo fails boot
// instead of the first call.
func checkHandler(d *op.Descriptor, handler any) error {
	for _, ti := range []op.TypeInfo{d.Input, d.Output} {
		if got, want := reflect.TypeOf(ti.New()), reflect.PointerTo(ti.Type); got != want {
			return fmt.Errorf("TypeInfo for %v has a New that returns %v, want %v (use op.TypeOf)", ti.Type, got, want)
		}
	}
	ht := reflect.TypeOf(handler)
	want := reflect.FuncOf(
		[]reflect.Type{contextType, reflect.PointerTo(d.Input.Type)},
		[]reflect.Type{reflect.PointerTo(d.Output.Type), errorType}, false)
	switch {
	case ht != want:
		return fmt.Errorf("handler is %v, want %v", ht, want)
	case reflect.ValueOf(handler).IsNil():
		return fmt.Errorf("handler is a nil %v", ht)
	}
	return nil
}

var contextType = reflect.TypeFor[context.Context]()

// Intercept attaches an interceptor before or after a stage of every
// operation's pipeline.
//
// Interceptors at Before and After a stage that acts on the way in (route to
// validate meaning) run before and after that stage's work. Route has already
// matched by the time the pipeline starts, so Before(StageRoute) is simply the
// outermost position. Commit hooks and encode act on the way out: an After
// interceptor there sees the output after the stage did its work, a Before
// one sees it first. Before(StageHandle) and After(StageHandle) both wrap the
// handler directly; After is the inner one, so it sees the output first. See
// op.Compile for the full order.
func (r *Registry) Intercept(at op.Position, i op.Interceptor) {
	site := callerSite(2)
	switch {
	case !at.Stage.Valid() || (at.Where != op.BeforeStage && at.Where != op.AfterStage):
		r.errorf("Intercept: invalid position %v", at)
		return
	case i == nil:
		r.errorf("Intercept: the interceptor is nil")
		return
	}
	r.app.interceptors = append(r.app.interceptors, op.Placed{At: at, Name: r.module + " (" + site + ")", I: i})
}

// implementable lists the stages a module may implement. The kernel owns the
// others.
var implementable = map[op.Stage]bool{
	op.StageAuthenticate:   true,
	op.StageResolveContext: true,
	op.StageGate:           true,
	op.StagePreAuthorize:   true,
	op.StageAuthorize:      true,
	op.StageCommitHooks:    true,
	op.StageEncode:         true,
}

// ImplementStage installs the implementation of a pipeline stage, such as
// authentication or authorization, the same for every operation. Each stage
// has at most one implementation.
func (r *Registry) ImplementStage(s op.Stage, i op.Interceptor) {
	if i == nil {
		r.errorf("ImplementStage(%v): the implementation is nil", s)
		return
	}
	r.implementStage(s, "ImplementStage", func(*op.Descriptor) (op.Interceptor, error) { return i, nil })
}

// PrepareStage installs the implementation of a pipeline stage, prepared
// once for each operation while New compiles the pipelines, so that work
// which depends only on the descriptor, such as checking its declaration or
// planning how to read its input, is done at boot rather than per call.
//
// prepare gets each operation's descriptor, which it must not modify. It
// returns the stage's interceptor for that operation, or nil when the stage
// has nothing to do for it, which leaves the stage out of its chain. An
// error fails boot, naming the operation. A stage the operation's security
// declaration needs can't be left out: a nil interceptor for it fails boot
// too. Each stage has at most one implementation.
func (r *Registry) PrepareStage(s op.Stage, prepare func(d *op.Descriptor) (op.Interceptor, error)) {
	if prepare == nil {
		r.errorf("PrepareStage(%v): the preparation is nil", s)
		return
	}
	r.implementStage(s, "PrepareStage", prepare)
}

func (r *Registry) implementStage(s op.Stage, method string, prepare func(d *op.Descriptor) (op.Interceptor, error)) {
	site := callerSite(3)
	if !implementable[s] {
		r.errorf("%s: the %v stage is implemented by the kernel", method, s)
		return
	}
	if prev, ok := r.app.stageImpls[s]; ok {
		r.errorf("the %v stage is already implemented by module %q (%s)", s, prev.module, prev.site)
		return
	}
	r.app.stageImpls[s] = stageImpl{prepare: prepare, module: r.module, site: site}
}

// compileOperations checks operations against each other and against the
// installed stages, then prepares every pipeline.
func (a *App) compileOperations() {
	type claim struct{ id, site string }
	ids := map[string]claim{}
	bindings := map[string]claim{}
	mux := http.NewServeMux()
	httpOwners := map[string]string{} // pattern -> operation ID
	httpPaths := map[string]string{}  // HTTP binding path -> operation ID
	rpcPaths := map[string]string{}   // RPC procedure path -> operation ID
	for _, o := range a.ops {
		if prev, ok := ids[o.desc.ID]; ok {
			a.bootErrs = append(a.bootErrs, fmt.Errorf("module %q (%s): operation %q is already registered at %s", o.module, o.site, o.desc.ID, prev.site))
			continue
		}
		ids[o.desc.ID] = claim{o.desc.ID, o.site}
		for _, b := range o.desc.Bindings {
			if hb, ok := b.(op.HTTP); ok {
				// ServeMux knows which patterns conflict, so ask it now
				// rather than when the transport mounts them.
				if id, ok := rpcPaths[hb.Path]; ok {
					a.bootErrs = append(a.bootErrs, fmt.Errorf("module %q (%s): operation %q binds %v, the path of an RPC procedure of operation %q", o.module, o.site, o.desc.ID, b, id))
					continue
				}
				if err := probePattern(mux, hb.String()); err != nil && !strings.Contains(err.Error(), "conflicts with") {
					a.bootErrs = append(a.bootErrs, fmt.Errorf("module %q (%s): operation %q binds %v, which is not a valid pattern: %v", o.module, o.site, o.desc.ID, b, err))
					continue
				} else if err != nil {
					a.bootErrs = append(a.bootErrs, fmt.Errorf("module %q (%s): operation %q binds %v, which conflicts with %s", o.module, o.site, o.desc.ID, b, httpOwner(err, httpOwners)))
					continue
				}
				httpOwners[hb.String()] = o.desc.ID
				httpPaths[hb.Path] = o.desc.ID
				continue
			}
			key := bindingKey(b)
			if prev, ok := bindings[key]; ok {
				a.bootErrs = append(a.bootErrs, fmt.Errorf("module %q (%s): operation %q binds %v, which operation %q already binds", o.module, o.site, o.desc.ID, b, prev.id))
				continue
			}
			bindings[key] = claim{o.desc.ID, o.site}
			if rb, ok := b.(op.RPC); ok {
				// The RPC transport serves procedures on the same ServeMux as
				// HTTP routes, as POSTs, so a binding can't be ambiguous with
				// one. A POST wildcard over a procedure's path is allowed: the
				// procedure wins where the rpc role runs, and the wildcard
				// serves that path on nodes that run only web.
				path := rb.String()
				if id, ok := httpPaths[path]; ok {
					a.bootErrs = append(a.bootErrs, fmt.Errorf("module %q (%s): operation %q binds %v, whose path operation %q binds over HTTP", o.module, o.site, o.desc.ID, b, id))
					continue
				}
				if err := probePattern(mux, "POST "+path); err != nil {
					a.bootErrs = append(a.bootErrs, fmt.Errorf("module %q (%s): operation %q binds %v, whose path %s conflicts with %s", o.module, o.site, o.desc.ID, b, path, httpOwner(err, httpOwners)))
					continue
				}
				rpcPaths[path] = o.desc.ID
				httpOwners["POST "+path] = o.desc.ID
			}
		}
		for _, n := range securityNeeds(&o.desc) {
			if _, ok := a.stageImpls[n.stage]; !ok {
				a.bootErrs = append(a.bootErrs, fmt.Errorf("module %q (%s): operation %q %s, but no module implements the %v stage", o.module, o.site, o.desc.ID, n.why, n.stage))
			}
		}
	}

	kernelStages := map[op.Stage]op.Interceptor{
		op.StageAdmit:           a.admit,
		op.StageDecode:          decodeStage,
		op.StageValidateShape:   validateStage(func(d *op.Descriptor) func(context.Context, any) *op.ValidationError { return d.Shape }),
		op.StageValidateMeaning: validateStage(func(d *op.Descriptor) func(context.Context, any) *op.ValidationError { return d.Meaning }),
	}
	for _, o := range a.ops {
		if _, dup := a.operations.byID[o.desc.ID]; dup {
			continue
		}
		d := o.desc
		stages, ok := a.prepareStages(o, &d, kernelStages)
		if !ok {
			continue
		}
		inv, steps := op.Compile(o.handler, op.Plan{Stages: stages, Placed: a.interceptors})
		x := &Operation{Desc: &d, Module: o.module, Site: o.site, Steps: steps, inType: reflect.PointerTo(d.Input.Type)}
		// The invoker always runs this operation's descriptor, whatever the
		// caller put in the call.
		x.Invoke = func(ctx context.Context, call *op.Call) (any, error) {
			call.Desc = x.Desc
			if call.Request == nil {
				call.Request = &op.Request{}
			}
			return inv(ctx, call)
		}
		a.operations.all = append(a.operations.all, x)
		a.operations.byID[d.ID] = x
	}
}

// securityNeed is a stage an operation's security declaration can't run
// without, and why.
type securityNeed struct {
	stage op.Stage
	why   string
}

// securityNeeds lists the stages d's security declaration needs.
func securityNeeds(d *op.Descriptor) []securityNeed {
	var needs []securityNeed
	sec := &d.Security
	if !sec.Public {
		needs = append(needs, securityNeed{op.StagePreAuthorize, "requires permission for " + sec.Action})
	}
	if sec.Resource != nil {
		needs = append(needs, securityNeed{op.StageAuthorize, "checks access to a " + sec.Resource.Kind})
	}
	if len(sec.Schemes) > 0 {
		needs = append(needs, securityNeed{op.StageAuthenticate, "restricts authentication schemes"})
	}
	if len(sec.Inputs) > 0 {
		needs = append(needs, securityNeed{op.StageResolveContext, "names context inputs"})
	}
	if len(sec.Contexts) > 0 {
		needs = append(needs,
			securityNeed{op.StageResolveContext, "accepts only some operating contexts"},
			securityNeed{op.StageGate, "accepts only some operating contexts"})
	}
	return needs
}

// prepareStages returns the stage implementations operation o runs: the
// kernel's, and each module's as prepared for d. It reports false, having
// recorded why, when a preparation fails or leaves out a stage o's security
// declaration needs.
func (a *App) prepareStages(o registeredOp, d *op.Descriptor, kernel map[op.Stage]op.Interceptor) (map[op.Stage]op.Interceptor, bool) {
	stages := make(map[op.Stage]op.Interceptor, len(kernel)+len(a.stageImpls))
	for s, i := range kernel {
		stages[s] = i
	}
	ok := true
	failed := map[op.Stage]bool{}
	for s := op.StageRoute; s <= op.StageEncode; s++ {
		impl, has := a.stageImpls[s]
		if !has {
			continue
		}
		i, err := impl.prepare(d)
		if err != nil {
			a.bootErrs = append(a.bootErrs, fmt.Errorf("module %q (%s): operation %q: the %v stage of module %q: %w", o.module, o.site, d.ID, s, impl.module, err))
			ok, failed[s] = false, true
			continue
		}
		if i != nil {
			stages[s] = i
		}
	}
	for _, n := range securityNeeds(d) {
		if impl, has := a.stageImpls[n.stage]; has && stages[n.stage] == nil && !failed[n.stage] {
			a.bootErrs = append(a.bootErrs, fmt.Errorf("module %q (%s): operation %q %s, but module %q (%s) leaves the %v stage out of its pipeline", o.module, o.site, d.ID, n.why, impl.module, impl.site, n.stage))
			ok = false
		}
	}
	return stages, ok
}

// probePattern registers pattern on a scratch ServeMux, turning its panic on
// a malformed or conflicting pattern into an error.
func probePattern(mux *http.ServeMux, pattern string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	mux.Handle(pattern, http.NotFoundHandler())
	return nil
}

// httpOwner names the operation that owns the pattern ServeMux's error
// mentions, or repeats the error when it can't tell.
func httpOwner(err error, owners map[string]string) string {
	msg := err.Error()
	for pattern, id := range owners {
		if strings.Contains(msg, `"`+pattern+`"`) {
			return fmt.Sprintf("%s of operation %q", pattern, id)
		}
	}
	return msg
}

func bindingKey(b op.Binding) string {
	switch b := b.(type) {
	case op.RPC:
		return "rpc " + b.Service + "/" + b.Method
	case op.Topic:
		return "topic " + b.Name
	}
	return fmt.Sprintf("%T", b)
}

// rateLimitTimeout is how long counting a call may take before the call goes
// through uncounted, so a backend that hangs is an outage like any other.
const rateLimitTimeout = time.Second

// admit applies the operation's timeout and rate limit. The limit is kept per
// caller IP, or per key when the operation sets one; a call with no key, such
// as one made in process, isn't limited. A coordination error while counting
// lets the call through, so an outage of the backend doesn't take down every
// rate-limited operation; it is logged.
func (a *App) admit(next op.Invoker) op.Invoker {
	return func(ctx context.Context, call *op.Call) (any, error) {
		p := &call.Desc.Policies
		if p.Timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, p.Timeout)
			defer cancel()
		}
		if rl := p.RateLimit; rl != nil {
			key := call.Request.Peer
			if rl.Key != nil {
				key = rl.Key(call)
			}
			if key != "" {
				cctx, cancel := context.WithTimeout(ctx, rateLimitTimeout)
				n, err := a.backend.Counters().Add(cctx, "galleon/ratelimit/"+call.Desc.ID+"/"+key, 1, rl.Window)
				cancel()
				switch {
				case err != nil:
					a.log.WarnContext(ctx, "rate limit not checked: counting failed", "operation", call.Desc.ID, "error", err)
				case n > rl.Limit:
					return nil, errs.New(errs.TooManyRequests, "galleon.rate_limited", "too many requests", errs.RetryInfo{After: rl.Window})
				}
			}
		}
		return next(ctx, call)
	}
}

func decodeStage(next op.Invoker) op.Invoker {
	return func(ctx context.Context, call *op.Call) (any, error) {
		if call.Input == nil {
			if call.Request == nil || call.Request.Decode == nil {
				return nil, errs.New(errs.Internal, "galleon.no_decoder", "")
			}
			in := call.Desc.Input.New()
			if err := call.Request.Decode(in); err != nil {
				return nil, err
			}
			call.Input = in
		}
		return next(ctx, call)
	}
}

func validateStage(pick func(*op.Descriptor) func(context.Context, any) *op.ValidationError) op.Interceptor {
	return func(next op.Invoker) op.Invoker {
		return func(ctx context.Context, call *op.Call) (any, error) {
			if v := pick(call.Desc); v != nil {
				if err := v(ctx, call.Input).Err(); err != nil {
					return nil, err
				}
			}
			return next(ctx, call)
		}
	}
}

// Middleware adds outer HTTP middleware, which runs before routing for every
// request the HTTP transport serves. It suits concerns that don't depend on
// the operation, such as CORS or compression; any func(http.Handler)
// http.Handler from the Go ecosystem works. Middleware runs in registration
// order, earliest outermost.
func (r *Registry) Middleware(mw func(http.Handler) http.Handler) {
	if mw == nil {
		r.errorf("Middleware: the middleware is nil")
		return
	}
	r.app.middleware.list = append(r.app.middleware.list, mw)
}

// HTTPMiddleware is the outer middleware modules registered. The kernel
// provides it for the HTTP transport.
type HTTPMiddleware struct {
	list []func(http.Handler) http.Handler
}

// Wrap returns h wrapped in every middleware, earliest outermost.
func (m *HTTPMiddleware) Wrap(h http.Handler) http.Handler {
	for i := len(m.list) - 1; i >= 0; i-- {
		h = m.list[i](h)
	}
	return h
}
