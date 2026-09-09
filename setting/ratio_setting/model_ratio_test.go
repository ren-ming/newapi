package ratio_setting

import "testing"

// 后台 CompletionRatio option 必须优先于内置硬编码兜底表（计费路径 service/quota 走 GetCompletionRatio）
func TestCompletionRatioOptionOverridesHardcoded(t *testing.T) {
	if err := UpdateCompletionRatioByJSONString(`{"gpt-5.6-sol":4.5}`); err != nil {
		t.Fatal(err)
	}
	if got := GetCompletionRatio("gpt-5.6-sol"); got != 4.5 {
		t.Fatalf("gpt-5.6-sol: want option value 4.5, got %v", got)
	}
	info := GetCompletionRatioInfo("gpt-5.6-sol")
	if info.Ratio != 4.5 || info.Locked {
		t.Fatalf("gpt-5.6-sol info: want {4.5 locked=false}, got %+v", info)
	}

	// option 未配置的模型回落到硬编码兜底值
	if err := UpdateCompletionRatioByJSONString(`{}`); err != nil {
		t.Fatal(err)
	}
	if got := GetCompletionRatio("gpt-5.6-sol"); got != 8 {
		t.Fatalf("gpt-5.6-sol fallback: want 8, got %v", got)
	}
	if got := GetCompletionRatio("gpt-4o"); got != 4 {
		t.Fatalf("gpt-4o fallback: want 4, got %v", got)
	}
}
