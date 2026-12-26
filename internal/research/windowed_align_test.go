// windowed_align_test.go — §DATA-WINDOW-ALIGN 2026-12-07：断点键口径位锁。
//
// 断点键是"改了对齐策略后旧缓存会不会复用"的唯一闸门：al 口径位不进口径 —— 第二晚仍命中
// 按旧起点算出来的缓存，新因子照样进不了池且日志看不出来。这里锁三件事：
//
//	① strict（缺省）与现状逐字节同键（回归锁，升级不改变老缓存）；
//	② align 与 strict 不同键（口径位真的把缓存切开了）；
//	③ al 位排在 panelAssemblyTag 之前、adjBasisTag 仍留末尾（adj_basis_test 靠 TrimSuffix 造旧键）。
//
// English: resume-key tags for data-window alignment — strict stays byte-identical, align rolls a
// fresh key, and `al` sits before panelAssemblyTag while adjBasisTag stays last.
package research

import (
	"strings"
	"testing"
)

// TestStrictPolicyByteIdentical strict 下断点键与"不传口径位"完全一致（默认即现行为）。
func TestStrictPolicyByteIdentical(t *testing.T) {
	marker := testBasisFor("dv-a", "evhash001").Marker
	base := discoveryResumeKey("20200101", "20260821", 5, 20, 60,
		[]string{"FlowToday", "Mom20"}, []string{"600519.SH"}, nil, "strict", "legacy-split/0/0/0/0/0", "grid/0", marker)
	// 用 resumeTagsOf 的 strict 归一结果造第二把键，二者必须逐字相同。
	align, wf, sm := resumeTagsOf(DiscoverOpts{AvailabilityPolicy: "strict"})
	again := discoveryResumeKey("20200101", "20260821", 5, 20, 60,
		[]string{"Mom20", "FlowToday"}, []string{"600519.SH"}, nil, align, wf, sm, marker)
	if base != again {
		t.Fatalf("strict 下断点键必须逐字节一致（因子顺序无关）：\n%s\n%s", base, again)
	}
}

// TestAlignPolicyRotatesKey align 必须与 strict 不同键（否则旧缓存被复用，对齐等于没做）。
func TestAlignPolicyRotatesKey(t *testing.T) {
	marker := testBasisFor("dv-a", "evhash001").Marker
	strict := discoveryResumeKey("20200101", "20260821", 5, 20, 60,
		[]string{"FlowToday"}, []string{"600519.SH"}, nil, "strict", "legacy-split/0/0/0/0/0", "grid/0", marker)
	align := discoveryResumeKey("20200101", "20260821", 5, 20, 60,
		[]string{"FlowToday"}, []string{"600519.SH"}, nil, "align", "legacy-split/0/0/0/0/0", "grid/0", marker)
	if strict == align {
		t.Fatalf("align 与 strict 断点键相同（缓存不会失效）")
	}
	if !strings.Contains(align, "alalign") {
		t.Fatalf("align 断点键缺少 al 口径位：%s", align)
	}
}

// TestAlignTagOrder al 位在 panelAssemblyTag 之前，adjBasisTag 仍在末尾（位置契约）。
func TestAlignTagOrder(t *testing.T) {
	marker := testBasisFor("dv-a", "evhash001").Marker
	k := discoveryResumeKey("20200101", "20260821", 5, 20, 60,
		[]string{"FlowToday"}, []string{"600519.SH"}, nil, "align", "legacy-split/0/0/0/0/0", "grid/0", marker)
	ai := strings.Index(k, "|al")
	pi := strings.Index(k, panelAssemblyTag)
	if ai < 0 || pi < 0 || ai > pi {
		t.Fatalf("al 口径位必须排在 panelAssemblyTag 之前：%s", k)
	}
	if !strings.HasSuffix(k, marker) {
		t.Fatalf("断点键必须以复权口径位结尾（TrimSuffix 造旧键依赖此形状）：%s", k)
	}
}
