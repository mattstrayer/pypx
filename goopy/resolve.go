package goopy

import (
	"fmt"

	"github.com/pypx/goopy/model"
	"github.com/pypx/goopy/wheel"
)

// maxResolverSteps bounds the work of resolving the imports of one package. A step
// is a name looked at, an import read or a lookup made. Re-exports through star
// imports can multiply: a few thousand small modules can bind the same names to each
// other in a way that takes a billion steps, and the cost is not in their size, so no
// limit on size catches it. A package that passes the limit is refused as too large,
// which does not depend on the machine, so the result can be cached like any other.
// The heaviest real package measured, pulumi-aws with 3,000 modules, takes 200,000
// steps.
const maxResolverSteps = 5_000_000

// maxAliases bounds how many names a package re-exports from other modules. The
// aliases are what the API serves, so their count is also the size of the result.
// Without a bound, a thousand modules that each re-export the same thousand names
// make a million aliases from a few kilobytes of source. Real packages publish up to
// 17,000.
const maxAliases = 500_000

// ctxCheckSteps is how many steps pass between looks at ctx.
const ctxCheckSteps = 1 << 16

// resolverStop is what spend panics with to end the resolver wherever it stands,
// so that none of its loops needs a way out of its own. resolve turns it back into
// an error.
type resolverStop struct{ err error }

// spend charges n steps and ends the resolver if they pass the limit or ctx ends.
func (r *resolver) spend(n int) {
	r.steps += n
	if r.steps > maxResolverSteps {
		panic(resolverStop{fmt.Errorf("%w: resolving the imports took more than %d steps", wheel.ErrTooLarge, maxResolverSteps)})
	}
	if r.steps-r.checked >= ctxCheckSteps {
		r.checked = r.steps
		if err := r.ctx.Err(); err != nil {
			panic(resolverStop{err})
		}
	}
}

// resolve runs the phases that read modules against each other.
func (r *resolver) resolve(parsed []*parsedModule) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			stop, ok := rec.(resolverStop)
			if !ok {
				panic(rec)
			}
			err = stop.err
		}
	}()
	r.settleStubDefinitions(parsed)
	r.resolveConstructors(parsed)
	r.publishExports(parsed)
	return nil
}

// bindingsOf returns the imports that bind name in pm, in source order. A star
// import binds nothing by itself and is not in the list.
func (pm *parsedModule) bindingsOf(name string) []*model.Import {
	pm.indexImports()
	return pm.bindings[name]
}

// starImports returns the star imports of pm, in source order.
func (pm *parsedModule) starImports() []*model.Import {
	pm.indexImports()
	return pm.stars
}

// indexImports sorts the imports of pm by the name each binds, once, so a lookup
// reads the few imports of its name and not all of them.
func (pm *parsedModule) indexImports() {
	if pm.indexed {
		return
	}
	pm.indexed = true
	pm.bindings = make(map[string][]*model.Import, len(pm.mod.ImportFroms))
	for _, imp := range pm.mod.ImportFroms {
		if imp.Name == "*" {
			pm.stars = append(pm.stars, imp)
			continue
		}
		b := importBinding(imp)
		pm.bindings[b] = append(pm.bindings[b], imp)
	}
}
