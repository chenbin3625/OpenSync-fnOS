package provider

import "testing"

func TestValidateWebDAVConfig(t *testing.T) {
	tests := []struct {
		name    string
		config  map[string]string
		wantErr bool
	}{
		{name: "missing url", config: map[string]string{}, wantErr: true},
		{name: "blank url", config: map[string]string{"url": "   "}, wantErr: true},
		{name: "non http scheme", config: map[string]string{"url": "ftp://dav.example.com"}, wantErr: true},
		{name: "missing host", config: map[string]string{"url": "https:///dav"}, wantErr: true},
		{name: "embedded credentials", config: map[string]string{"url": "https://user:pass@dav.example.com"}, wantErr: true},
		{name: "query string", config: map[string]string{"url": "https://dav.example.com/dav?token=1"}, wantErr: true},
		{name: "fragment", config: map[string]string{"url": "https://dav.example.com/dav#frag"}, wantErr: true},
		{name: "masked password", config: map[string]string{"url": "https://dav.example.com/dav", "pass": "********"}, wantErr: true},
		{name: "valid http", config: map[string]string{"url": "http://dav.example.com/dav"}},
		{name: "valid https path", config: map[string]string{"url": "HTTPS://dav.example.com/remote.php/dav/files/user"}},
		{name: "nutstore default url", config: map[string]string{"vendor": "nutstore"}},
		{name: "nutstore https url", config: map[string]string{"vendor": "Nutstore", "url": "https://dav.jianguoyun.com/dav/"}},
		{name: "nutstore http url", config: map[string]string{"vendor": "nutstore", "url": "http://dav.jianguoyun.com/dav/"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateWebDAVConfig(tc.config)
			if tc.wantErr && err == nil {
				t.Fatal("expected validation error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}
