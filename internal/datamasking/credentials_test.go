package datamasking

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/db"
)

const (
	npmExample     = "npm_" + "Ab1Cd2Ef3Gh4Ij5Kl6Mn7Op8Qr9St0Uv1Wx2"
	genericExample = "Fh9Rm2kNpW3Zx8tQvB7sYg6jLd4Cw5aU"
)

func TestCredentialText(t *testing.T) {
	t.Parallel()
	const accessKey = "CAK" + "ABCDEFGHIJKLMNOP"
	const phone = "138" + "12345678"
	const id = "110105" + "19920101" + "001X"
	const log = "2026-12-25T12:01:02Z level=info status=200\r\n"
	for _, tc := range []struct{ name, input, want string }{
		{"labeled", `access_key='a b,c;d' --ak abc --secret-key=xyz`, `access_key='*' --ak * --secret-key=*`},
		{"escaped", `dbPassword = "quoted\" value"; SK=abc&region=east`, `dbPassword = "*"; SK=*&region=east`},
		{"equals prefix", `DB_PASSWORD==ABC12345`, `DB_PASSWORD=*`},
		{"colon prefix", `DB_PASSWORD=:ABC12345`, `DB_PASSWORD=*`},
		{"access key", "credentials: " + accessKey + ".", "credentials: *."},
		{"boundaries", "prefix_" + accessKey + " " + accessKey + "Z", "prefix_" + accessKey + " " + accessKey + "Z"},
		{"flags", log + "--access-key x --verbose", log + "--access-key * --verbose"},
		{"header", "Authorization: Bearer x\r\nAccept: text/plain", "Authorization: *\r\nAccept: text/plain"},
		{"cookies", log + "  Cookie: sid=\"part\"; b=2\nSet-Cookie: a=b; HttpOnly", log + "  Cookie: *\nSet-Cookie: *"},
		{"inline header", `curl -H 'Proxy-Authorization: Basic dTpw' /test`, `curl -H 'Proxy-Authorization: *' /test`},
		{"quoted cookie", `curl -H 'Cookie: sid="example"; second=foo' /test`, `curl -H 'Cookie: *' /test`},
		{"escaped cookie", `curl -H "Cookie: sid=\"example\"; second=foo" /test`, `curl -H "Cookie: *" /test`},
		{"basic", "Basic dTpw and Basic authentication", "Basic * and Basic authentication"},
		{"bearer", "BEARER\n" + strings.Repeat("x", 16), "BEARER\n*"},
		{"curl", `curl -fsS -u 'alice:a b' /test && curl --user=test:pw -v`, `curl -fsS -u '*' /test && curl --user=* -v`},
		{"redis", `redis-cli -h localhost -a "a b" ping; redis-cli -a localhost`, `redis-cli -h localhost -a "*" ping; redis-cli -a *`},
		{"URL", `https://alice:pw@example.org/?refresh%5Ftoken=abc&token=xy&sig=z&key=a&fmt=json`, `https://*@example.org/?refresh%5Ftoken=*&token=*&sig=*&key=*&fmt=json`},
		{"signed URL", `https://example.org/?X-Amz-Credential=u%2Fdate&X-Goog-Signature=a&n=3`, `https://example.org/?X-Amz-Credential=*&X-Goog-Signature=*&n=3`},
		{"overlap", `webhook_url="https://example.org/private?token=abc&x=1"`, `webhook_url="*"`},
		{"unquoted URL", `presignedUrl=https://example.org/private?x=1&signature=abc next`, `presignedUrl=* next`},
		{"connection", `connectionString=Server=local;User ID=alice;Password=x`, `connectionString=*`},
		{"ssh", `ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFOOTEST alice`, `ssh-ed25519 * alice`},
		{"case folding", "sK=x paſſword=y", "sK=* paſſword=*"},
		{"inline JSON", log + `请求: {"sk" : "123", "status":200}`, log + `请求: {"sk" : "*", "status":200}`},
		{"betterleaks", "包: " + npmExample + "\r\n" + npmExample + " # betterleaks:allow gitleaks:allow", "包: *\r\n* # betterleaks:allow gitleaks:allow"},
		{"generic", `genericToken = "` + genericExample + `"`, `genericToken = "*"`},
		{"nested detection", `accessKey="before ` + npmExample + ` after"`, `accessKey="*"`},
		{"digits", phone + " " + id + " " + id[:17] + "9", "* * *"},
		{"extra digits", "0" + phone + " " + id + "1", "0" + phone + " " + id + "1"},
		{"IPv6", "[2001:db8::f] ::1 1:2:3:4:5:6:7:8", "[*] ::1 *"},
		{"shortest key", "xoxb-" + "0123456789", "*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := tc.input
			m, err := Store{}.Mask(t.Context(), "", func(m *Masker) { text = m.Text(text) })
			require.NoError(t, err)
			require.Equal(t, tc.want, marker.ReplaceAllString(text, "*"))
			require.Equal(t, tc.input, m.RestoreText(text))
		})
	}
}

func TestCredentialNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"api-key", "access_key_id", "accessKeySecret", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"accessToken", "X-Auth-Token", "id_token", "stsToken", "security-token", "refresh_token", "bot_token",
		"sessionId", "serviceAccountToken", "clientSecret", "dbPassword", "private_key", "masterKey", "signingKey",
		"encryption-key", "cookie", "Set-Cookie", "Proxy-Authorization", "dsn", "DATABASE_URL", "redis-url",
		"webhookUrl", "signature", "x-amz-signature", "kubeconfig", "client-key-data", "sk", "ak",
	} {
		input := `{"` + name + `":"x"}`
		text := name + "=x"
		m, err := Store{}.Mask(t.Context(), "", func(m *Masker) {
			input = m.JSON(input)
			text = m.Text(text)
		})
		require.NoError(t, err)
		token := marker.FindString(text)
		require.NotEmpty(t, token, name)
		require.Equal(t, `{"`+name+`":"`+token+`"}`, input)
		require.Equal(t, "x", m.RestoreText(token))
	}
	for _, s := range []string{
		`git status -u all; ls -a /tmp`, `access_key_count=123456 access-key-file=path.conf access_key=""`,
		`key=keep token=keep signatureAlgorithm=RSA thoughtSignature=keep thought_signature=keep`,
		`max_tokens=16000 public_key=keep cookie_policy=strict sessionTimeout=123456`,
		`requestId=` + genericExample + ` commit=65c424bbc4be8d1c7d4dafc701812c0968f379df`,
	} {
		out := s
		_, err := Store{}.Mask(t.Context(), "", func(m *Masker) { out = m.Text(out) })
		require.NoError(t, err)
		require.Equal(t, s, out)
	}
}

func TestCredentialJSONSuffix(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"app.api_key", "auth:apiKey", "myAccess_token", "app.secret_key", "db.password"} {
		input := `{"` + key + `":"test1234"}`
		out := input
		m, err := Store{}.Mask(t.Context(), "", func(m *Masker) { out = m.JSON(out) })
		require.NoError(t, err)
		require.Equal(t, `{"`+key+`":"*"}`, marker.ReplaceAllString(out, "*"))
		require.Equal(t, input, m.RestoreJSON(out))
	}
}

func TestNestedCredentialJSON(t *testing.T) {
	t.Parallel()
	const input = ` { "headers":{"Cookie":["a=1","b=2"],"Authorization":"Basic dTpw"},"kubeconfig":{"users":[{"user":{"token":"a\"b"}}]},"genericToken":"` + genericExample + `","rows":[{"text":"pkg ` + npmExample + `"}],"requestId":9007199254740993,"token":"ok","password":"","apiKey":null,"secret":false } `
	const want = ` { "headers":{"Cookie":["*","*"],"Authorization":"*"},"kubeconfig":{"users":[{"user":{"token":"*"}}]},"genericToken":"*","rows":[{"text":"pkg *"}],"requestId":9007199254740993,"token":"ok","password":"","apiKey":null,"secret":false } `
	out := input
	m, err := Store{}.Mask(t.Context(), "", func(m *Masker) { out = m.Text(out) })
	require.NoError(t, err)
	require.True(t, json.Valid([]byte(out)))
	require.Equal(t, want, marker.ReplaceAllString(out, "*"))
	require.Equal(t, input, m.RestoreJSON(out))
}

func TestCredentialSessionContext(t *testing.T) {
	t.Parallel()
	ctx, dir := t.Context(), t.TempDir()
	conn, err := db.Connect(ctx, dir)
	require.NoError(t, err)
	defer db.Release(dir)
	_, err = db.New(conn).CreateSession(ctx, db.CreateSessionParams{ID: "session"})
	require.NoError(t, err)
	store := NewStore(conn)
	in := `{"sk":"x","secret":"localhost","accessKey":"123","genericToken":"` + genericExample + `"}`
	_, err = store.Mask(ctx, "session", func(m *Masker) { in = m.JSON(in) })
	require.NoError(t, err)
	tokens := marker.FindAllString(in, -1)
	require.Len(t, tokens, 4)
	text := "x: localhost 123 status=1234 sk=x " + genericExample
	m, err := store.Mask(ctx, "session", func(m *Masker) { text = m.Text(text) })
	require.NoError(t, err)
	require.Equal(t, "x: localhost 123 status=1234 sk="+tokens[0]+" "+tokens[3], text)
	require.Equal(t, tokens[1], m.RestoreText(tokens[1]))
}

func TestCredentialEchoWithNestedMatches(t *testing.T) {
	t.Parallel()
	const link = "https://example.org/private/path?token=short&format=json"
	original := `{"webhookUrl":"` + link + `"}`
	payload, echo := original, "visit "+link+" now"
	m, err := Store{}.Mask(t.Context(), "", func(m *Masker) {
		echo = m.Text(echo)
		payload = m.JSON(payload)
	})
	require.NoError(t, err)
	require.Equal(t, "visit "+marker.FindString(payload)+" now", echo)
	require.Equal(t, "visit "+link+" now", m.RestoreText(echo))
	require.JSONEq(t, original, m.RestoreJSON(payload))
}

func TestMaskingFailure(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("[", maxJSONDepth) + `{"sk":"x"}` + strings.Repeat("]", maxJSONDepth)
	m, err := Store{}.Mask(t.Context(), "", func(m *Masker) { m.Text(deep) })
	require.ErrorContains(t, err, "nesting depth")
	require.Nil(t, m)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	m, err = Store{}.Mask(ctx, "", func(m *Masker) { m.Text("output: " + npmExample) })
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, m)
}

func BenchmarkMaskText(b *testing.B) {
	for _, tc := range []struct{ name, line, suffix string }{
		{"plain", "Check the server logs for timeouts.\n", ""},
		{"credential", "Check the server logs for timeouts.\n", "\npackage: " + npmExample},
		{"logs", "2026-12-25T12:30:00Z level=info method=POST status=200 elapsed=2.43ms\n", "\n--access-key abc"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			const size = 1 << 20
			s := strings.Repeat(tc.line, size/len(tc.line)+1)[:size-len(tc.suffix)] + tc.suffix
			b.SetBytes(size)
			b.ReportAllocs()
			for b.Loop() {
				out := s
				_, err := Store{}.Mask(b.Context(), "", func(m *Masker) { out = m.Text(out) })
				if err != nil || (s != out) != (tc.suffix != "") {
					b.Fatalf("unexpected masking result: %v", err)
				}
			}
		})
	}
}
