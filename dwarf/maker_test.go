package dwarf

import (
	"debug/gosym"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"sync"
	"testing"
)

type D struct {
	_ string
}

var exeHelper *DwarfMaker

func Init() {
	path, err := os.Executable()
	if err != nil {
		panic(err)
	}
	exeHelper = NewDwarfMaker()
	exeHelper.Init(&path)
}

func (*D) Show(shangzebei string) {
	fmt.Println("aaa")
}

func Add(int2 int, s string) {

}

func inlineCallee(secretCalleeParam string, extra int) string {
	return secretCalleeParam
}

func OuterWithInlinedCall(userName string, count int) string {
	return inlineCallee(userName, count)
}

func SmallInlinedHandler(token string, limit int) string {
	return token
}

func UnnamedBlankParams(_ string, id int, _ bool, tag string) {}

func UnnamedNoIdentParams(string, int) {}

func GenericHandler[T any](item T, page int) string {
	return fmt.Sprintf("%v:%d", item, page)
}

type samplePayload struct {
	Key string
}

func TestError(t *testing.T) {
	Init()
	dd := &D{}
	kk, err := exeHelper.LookFun(dd.Show)
	if err != nil {
		t.Fatalf("LookFun(dd.Show) failed: %v", err)
	}
	if len(kk.Args) != 1 || kk.Args[0].Name != "shangzebei" || kk.Args[0].Typ != reflect.TypeOf("") {
		t.Fatalf("LookFun(dd.Show) = %#v, want [shangzebei string]", kk.Args)
	}
}

func TestMethodExpression(t *testing.T) {
	Init()
	meta, err := exeHelper.LookFun((*D).Show)
	if err != nil {
		t.Fatalf("LookFun((*D).Show) failed: %v", err)
	}
	if len(meta.Args) != 2 {
		t.Fatalf("LookFun((*D).Show) args len = %d, want 2: %#v", len(meta.Args), meta.Args)
	}
	if meta.Args[0].Typ != reflect.TypeOf(&D{}) {
		t.Errorf("arg[0].Typ = %v, want *D", meta.Args[0].Typ)
	}
	if meta.Args[1].Name != "shangzebei" || meta.Args[1].Typ != reflect.TypeOf("") {
		t.Errorf("arg[1] = %#v, want shangzebei string", meta.Args[1])
	}
}

func TestFunBase(t *testing.T) {
	Init()
	pp, err := exeHelper.LookFun(Add)
	if err != nil {
		t.Fatalf("LookFun(Add) failed: %v", err)
	}
	if len(pp.Args) != 2 || pp.Args[0].Name != "int2" || pp.Args[1].Name != "s" {
		t.Fatalf("LookFun(Add) = %#v, want [int2 s]", pp.Args)
	}
}

func TestClosure(t *testing.T) {
	Init()
	handler := func(keyword string, page int) any {
		return keyword
	}
	meta, err := exeHelper.LookFun(handler)
	if err != nil {
		t.Fatalf("LookFun(closure) failed: %v", err)
	}
	if len(meta.Args) != 2 || meta.Args[0].Name != "keyword" || meta.Args[1].Name != "page" {
		t.Fatalf("LookFun(closure) = %#v, want [keyword page]", meta.Args)
	}
}

func TestInlinedCallsDoNotPollute(t *testing.T) {
	Init()
	// Ensure direct call happens so compiler can inline both helpers.
	_ = SmallInlinedHandler("abc", 1)
	_ = OuterWithInlinedCall("bob", 2)

	meta1, err := exeHelper.LookFun(OuterWithInlinedCall)
	if err != nil {
		t.Fatalf("LookFun(OuterWithInlinedCall) failed: %v", err)
	}
	if len(meta1.Args) != 2 || meta1.Args[0].Name != "userName" || meta1.Args[1].Name != "count" {
		t.Fatalf("OuterWithInlinedCall args = %#v, want [userName count]", meta1.Args)
	}

	meta2, err := exeHelper.LookFun(SmallInlinedHandler)
	if err != nil {
		t.Fatalf("LookFun(SmallInlinedHandler) failed: %v", err)
	}
	if len(meta2.Args) != 2 || meta2.Args[0].Name != "token" || meta2.Args[1].Name != "limit" {
		t.Fatalf("SmallInlinedHandler args = %#v, want [token limit]", meta2.Args)
	}
}

func TestGenericHandlers(t *testing.T) {
	Init()
	fStr := GenericHandler[string]
	fStruct := GenericHandler[samplePayload]
	_ = fStr("x", 1)
	_ = fStruct(samplePayload{Key: "k"}, 2)

	for _, tc := range []struct {
		name    string
		fn      any
		wantTyp reflect.Type
	}{
		{"string", fStr, reflect.TypeOf("")},
		{"struct", fStruct, reflect.TypeOf(samplePayload{})},
	} {
		meta, err := exeHelper.LookFun(tc.fn)
		if err != nil {
			t.Fatalf("LookFun(GenericHandler[%s]) failed: %v", tc.name, err)
		}
		if len(meta.Args) != 2 || meta.Args[0].Name != "item" || meta.Args[0].Typ != tc.wantTyp ||
			meta.Args[1].Name != "page" || meta.Args[1].Typ != reflect.TypeOf(0) {
			t.Fatalf("GenericHandler[%s] args = %#v, want [item %v, page int]", tc.name, meta.Args, tc.wantTyp)
		}
	}
}

func TestUnnamedParamsAlignment(t *testing.T) {
	Init()
	meta1, err := exeHelper.LookFun(UnnamedBlankParams)
	if err != nil {
		t.Fatalf("LookFun(UnnamedBlankParams) failed: %v", err)
	}
	if len(meta1.Args) != 4 {
		t.Fatalf("UnnamedBlankParams len = %d, want 4: %#v", len(meta1.Args), meta1.Args)
	}
	if meta1.Args[1].Order != 1 || meta1.Args[1].Name != "id" || meta1.Args[1].Typ != reflect.TypeOf(0) {
		t.Errorf("arg[1] = %#v, want Order=1 Name=id Typ=int", meta1.Args[1])
	}
	if meta1.Args[3].Order != 3 || meta1.Args[3].Name != "tag" || meta1.Args[3].Typ != reflect.TypeOf("") {
		t.Errorf("arg[3] = %#v, want Order=3 Name=tag Typ=string", meta1.Args[3])
	}

	meta2, err := exeHelper.LookFun(UnnamedNoIdentParams)
	if err != nil {
		t.Fatalf("LookFun(UnnamedNoIdentParams) failed: %v", err)
	}
	if len(meta2.Args) != 2 || meta2.Args[0].Typ != reflect.TypeOf("") || meta2.Args[1].Typ != reflect.TypeOf(0) {
		t.Fatalf("UnnamedNoIdentParams = %#v, want [string, int]", meta2.Args)
	}
}

func TestNonFuncReturnsErrorNoPanic(t *testing.T) {
	Init()
	if _, err := exeHelper.LookFun(nil); err == nil {
		t.Error("LookFun(nil) expected error")
	}
	if _, err := exeHelper.LookFun(12345); err == nil {
		t.Error("LookFun(12345) expected error")
	}
	if _, err := exeHelper.LookFun("not-a-func"); err == nil {
		t.Error("LookFun(string) expected error")
	}
}

func TestStaticRegisterAndRelease(t *testing.T) {
	m := NewDwarfMaker()
	m.noDwarf = true // simulate stripped binary with no DWARF

	custom := func(a string, b int) {}
	if err := m.RegisterFuncMeta(custom, "customA", "customB"); err != nil {
		t.Fatalf("RegisterFuncMeta failed: %v", err)
	}
	meta, err := m.LookFun(custom)
	if err != nil {
		t.Fatalf("LookFun(custom) failed: %v", err)
	}
	if len(meta.Args) != 2 || meta.Args[0].Name != "customA" || meta.Args[1].Name != "customB" {
		t.Fatalf("static meta = %#v, want [customA customB]", meta.Args)
	}

	// Verify Release keeps already-cached DWARF entries readable.
	Init()
	if _, err := exeHelper.LookFun(Add); err != nil {
		t.Fatalf("LookFun(Add) before Release failed: %v", err)
	}
	exeHelper.Release()
	metaAfter, err := exeHelper.LookFun(Add)
	if err != nil {
		t.Fatalf("LookFun(Add) after Release failed: %v", err)
	}
	if len(metaAfter.Args) != 2 || metaAfter.Args[0].Name != "int2" {
		t.Fatalf("after Release = %#v", metaAfter.Args)
	}
}

func TestConcurrentLookFun(t *testing.T) {
	Init()
	var wg sync.WaitGroup
	dd := &D{}
	funcs := []any{Add, dd.Show, (*D).Show, GenericHandler[string], OuterWithInlinedCall}
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			fn := funcs[idx%len(funcs)]
			if _, err := exeHelper.LookFun(fn); err != nil {
				t.Errorf("concurrent LookFun(%d) failed: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
}

func TestPackageOfSymbol(t *testing.T) {
	cases := map[string]string{
		"main.main":                                                        "main",
		"go.aew.app/api.v1/dwarf.Add":                                      "go.aew.app/api.v1/dwarf",
		"go.aew.app/api.v1/dwarf.(*D).Show-fm":                             "go.aew.app/api.v1/dwarf",
		"go.aew.app/api.v1/test/rest.TestX.func1.1":                        "go.aew.app/api.v1/test/rest",
		"go.aew.app/api.v1/dwarf.Generic[go.aew.app/api.v1/def.Empty]":     "go.aew.app/api.v1/dwarf",
		"go.aew.app/api%2ev1.RootHandler":                                  "go.aew.app/api.v1",
		"main.Generic[...]":                                                "main",
		"type:.eq.sync/atomic.Pointer[os.dirInfo]":                         "",
	}
	for sym, want := range cases {
		if got := packageOfSymbol(sym); got != want {
			t.Errorf("packageOfSymbol(%q) = %q, want %q", sym, got, want)
		}
	}
}

func TestRegex(t *testing.T) {
	regexp.MustCompile("$go.aew.app/.+$")
}

func TestGoSym(t *testing.T) {
	b := gosym.Sym{Name: "main.init.0.func1"}
	fmt.Println(b.PackageName())
}

func BenchmarkDwarfInit(b *testing.B) {
	path, err := os.Executable()
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m := NewDwarfMaker()
		m.Init(&path)
	}
}

func BenchmarkLookFun(b *testing.B) {
	Init()
	// Warm up once
	if _, err := exeHelper.LookFun(Add); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := exeHelper.LookFun(Add); err != nil {
			b.Fatal(err)
		}
	}
}
