package browser

import "testing"

func TestNormalizeSelector(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "element-ui 展开箭头的 svg 退到 i",
			in:   `xpath=/html[1]/body[1]/div[1]/div[1]/aside[1]/div[1]/div[2]/div[1]/i[1]/svg[1]`,
			want: `xpath=/html[1]/body[1]/div[1]/div[1]/aside[1]/div[1]/div[2]/div[1]/i[1]`,
		},
		{
			name: "连续去掉多层 svg 子节点",
			in:   `xpath=/html/div/path[2]/tspan[1]`,
			want: `xpath=/html/div`,
		},
		{
			name: "裸 xpath 补前缀",
			in:   `/html/body/div/svg`,
			want: `xpath=/html/body/div`,
		},
		{
			name: "普通 CSS 原样保留",
			in:   `#submit`,
			want: `#submit`,
		},
		{
			name: "普通 xpath 原样保留",
			in:   `xpath=//div[@class="row"]`,
			want: `xpath=//div[@class="row"]`,
		},
		{
			name: "幂等",
			in:   `xpath=/html[1]/i[1]`,
			want: `xpath=/html[1]/i[1]`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeSelector(tc.in); got != tc.want {
				t.Fatalf("NormalizeSelector(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
