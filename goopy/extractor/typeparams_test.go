package extractor

import (
	"reflect"
	"testing"

	"github.com/pypx/goopy/model"
)

// Source: numpy 2.5 ships 1834 definitions with PEP 695 type parameters in its
// stubs, such as "def take[ScalarT: np.generic](...)" in numpy/_core/fromnumeric.pyi.
func TestTypeParamsReachTheModel(t *testing.T) {
	m := extract(`
def first[T](xs: list[T]) -> T: ...

def take[ScalarT: np.generic](a: ScalarT) -> ScalarT: ...

class Box[T: (int, str), *Ts, **P]: ...

class Pair[K, V = int]: ...

type Alias[T] = list[T] | None
`)
	want := map[string][]*model.TypeParam{
		"first": {{Name: "T", Kind: model.TypeParamVar}},
		"take":  {{Name: "ScalarT", Kind: model.TypeParamVar, Bound: "np.generic"}},
		"Box": {
			{Name: "T", Kind: model.TypeParamVar, Bound: "(int, str)"},
			{Name: "Ts", Kind: model.TypeParamTuple},
			{Name: "P", Kind: model.TypeParamSpec},
		},
		"Pair":  {{Name: "K", Kind: model.TypeParamVar}, {Name: "V", Kind: model.TypeParamVar, Default: "int"}},
		"Alias": {{Name: "T", Kind: model.TypeParamVar}},
	}
	got := map[string][]*model.TypeParam{}
	for _, f := range m.Functions {
		got[f.Name] = f.TypeParams
	}
	for _, c := range m.Classes {
		got[c.Name] = c.TypeParams
	}
	for _, a := range m.TypeAliases {
		got[a.Name] = a.TypeParams
	}
	for name, params := range want {
		if !reflect.DeepEqual(got[name], params) {
			t.Errorf("%s type params = %s, want %s", name, dumpTypeParams(got[name]), dumpTypeParams(params))
		}
	}
}

func dumpTypeParams(tps []*model.TypeParam) string {
	s := "["
	for i, tp := range tps {
		if i > 0 {
			s += ", "
		}
		s += tp.Kind + ":" + tp.Name + ":" + tp.Bound + "=" + tp.Default
	}
	return s + "]"
}

func TestStubTypeParamsFillAFunctionWithoutThem(t *testing.T) {
	base := extract("def take(a): pass\n")
	stub := extract("def take[ScalarT: np.generic](a: ScalarT) -> ScalarT: ...\n")
	MergeFunction(base.Functions[0], stub.Functions[0])
	if got := base.Functions[0].TypeParams; len(got) != 1 || got[0].Name != "ScalarT" {
		t.Errorf("merged type params = %s", dumpTypeParams(got))
	}
}

func TestStubTypeParamsFillAClassWithoutThem(t *testing.T) {
	base := extract("class Box: pass\n")
	stub := extract("class Box[T]: ...\n")
	MergeClass(base.Classes[0], stub.Classes[0])
	if got := base.Classes[0].TypeParams; len(got) != 1 || got[0].Name != "T" {
		t.Errorf("merged type params = %s", dumpTypeParams(got))
	}
}
