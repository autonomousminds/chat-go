package mention

import "testing"

func TestReplaceBare(t *testing.T) {
	tests := []struct{ in, want string }{
		{"@alice hi", "<@alice> hi"},
		{"hey @alice", "hey <@alice>"},
		{"read the docs.@everyone please", "read the docs.<@everyone> please"},
		{"ping @one and @two", "ping <@one> and <@two>"},
		{"price @ $5", "price @ $5"},
		{"Contact me at user@example.com", "Contact me at user@example.com"},
		{"ping support@vercel.com now", "ping support@vercel.com now"},
		{"see https://github.com/@vercel here", "see https://github.com/@vercel here"},
		{"http://example.com/@team", "http://example.com/@team"},
		{"twitter.com/@jack", "twitter.com/@jack"},
		{"run `ping @here` now", "run `ping @here` now"},
		{"```\nping @here\n```", "```\nping @here\n```"},
		{"`code` then @alice", "`code` then <@alice>"},
		{"ping <@123> now", "ping <@123> now"},
		{"see <at>bob</at>", "see <at>bob</at>"},
		{"unclosed <tag @bob", "unclosed <tag <@bob>"},
		{"café @bob", "café <@bob>"},
		{"hi @José, @Иван and @anna_ß", "hi <@José>, <@Иван> and <@anna_ß>"},
		{"mail josé@example.com", "mail josé@example.com"},
		{"你好@bob请看", "你好<@bob>请看"},
	}
	for _, tt := range tests {
		got := ReplaceBare(tt.in, func(_, name string) string { return "<@" + name + ">" })
		if got != tt.want {
			t.Errorf("ReplaceBare(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestReplaceBarePassesMentionAndName(t *testing.T) {
	var mention, name string
	got := ReplaceBare("hey @alice", func(m, n string) string {
		mention, name = m, n
		return "<at>" + n + "</at>"
	})
	if mention != "@alice" || name != "alice" || got != "hey <at>alice</at>" {
		t.Errorf("got %q (mention %q, name %q)", got, mention, name)
	}
}

func TestMaskCode(t *testing.T) {
	tests := []struct{ in, replacement, want string }{
		{"run `<@U1> help` now", " ", "run   now"},
		{"see\n```\n<@U1> help\n```\nthanks", " ", "see\n \nthanks"},
		{"<@U1> see `<@U2>`", " ", "<@U1> see  "},
		{"``` <@U1> help", " ", "`  <@U1> help"}, // the token survives
		{"`<@U1>\nhelp`", " ", "`<@U1>\nhelp`"},
		{"a `b` c", "", "a  c"},
	}
	for _, tt := range tests {
		if got := MaskCode(tt.in, tt.replacement); got != tt.want {
			t.Errorf("MaskCode(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
