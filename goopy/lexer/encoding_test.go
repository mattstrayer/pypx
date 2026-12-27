package lexer

import "testing"

func TestDecodeSourceCodingDeclaration(t *testing.T) {
	tests := []struct {
		name, src, want string
	}{
		{"latin-1 on the first line", "# -*- coding: latin-1 -*-\nx = \"Caf\xe9\"\n", "# -*- coding: latin-1 -*-\nx = \"Café\"\n"},
		{"iso-8859-1 spelling on the second line", "#!/usr/bin/python\n# vim: set fileencoding=iso-8859-1 :\nx = \"\xfc\"\n", "#!/usr/bin/python\n# vim: set fileencoding=iso-8859-1 :\nx = \"ü\"\n"},
		{"cp1252 maps the 0x80 to 0x9f block", "# coding: cp1252\nx = \"\x93q\x94 \x80\"\n", "# coding: cp1252\nx = \"“q” €\"\n"},
		{"windows-1252 alias", "# coding=windows-1252\nx = \"\x96\"\n", "# coding=windows-1252\nx = \"–\"\n"},
		{"utf-8 declaration is untouched", "# coding: utf-8\nx = \"é\"\n", "# coding: utf-8\nx = \"é\"\n"},
		{"no declaration is untouched", "x = \"\xe9\"\n", "x = \"\xe9\"\n"},
		{"declaration on the third line is ignored", "\n\n# coding: latin-1\nx = \"\xe9\"\n", "\n\n# coding: latin-1\nx = \"\xe9\"\n"},
		{"unsupported encoding is untouched", "# coding: shift_jis\nx = \"\x82\xa0\"\n", "# coding: shift_jis\nx = \"\x82\xa0\"\n"},
		{"code line before the comment ends the search", "x = 1\n# coding: latin-1\ny = \"\xe9\"\n", "x = 1\n# coding: latin-1\ny = \"\xe9\"\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(DecodeSource([]byte(tt.src))); got != tt.want {
				t.Errorf("DecodeSource = %q, want %q", got, tt.want)
			}
		})
	}
}
