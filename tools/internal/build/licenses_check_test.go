package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditThirdPartyNoticesRepoClean(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	if err := AuditThirdPartyNotices(root); err != nil {
		t.Fatalf("AuditThirdPartyNotices(repo) failed:\n%v", err)
	}
}

func TestClassifyLicenseText(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		wantSPDX string
		wantOK   bool
		wantForb string
	}{
		{
			name:     "MIT",
			text:     "MIT License\nPermission is hereby granted, free of charge, to any person obtaining a copy...",
			wantSPDX: "MIT",
			wantOK:   true,
		},
		{
			name:     "Apache-2.0",
			text:     "Apache License\nVersion 2.0, January 2004",
			wantSPDX: "Apache-2.0",
			wantOK:   true,
		},
		{
			name:     "BSD-3-Clause",
			text:     "Redistribution and use in source and binary forms, with or without modification... Neither the name of the authors nor...",
			wantSPDX: "BSD-3-Clause",
			wantOK:   true,
		},
		{
			name:     "BSD-2-Clause",
			text:     "Redistribution and use in source and binary forms... Redistributions in binary form must reproduce the above copyright notice...",
			wantSPDX: "BSD-2-Clause",
			wantOK:   true,
		},
		{
			name:     "Unlicense",
			text:     "This is free and unencumbered software released into the public domain.",
			wantSPDX: "Unlicense",
			wantOK:   true,
		},
		{
			name:     "GPL forbidden",
			text:     "GNU GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007",
			wantOK:   false,
			wantForb: "GPL",
		},
		{
			name:     "AGPL forbidden",
			text:     "GNU AFFERO GENERAL PUBLIC LICENSE\nVersion 3",
			wantOK:   false,
			wantForb: "AGPL",
		},
		{
			name:     "LGPL forbidden",
			text:     "GNU LESSER GENERAL PUBLIC LICENSE\nVersion 3",
			wantOK:   false,
			wantForb: "LGPL",
		},
		{
			name:     "Unknown rejected",
			text:     "All rights reserved. Proprietary internal license.",
			wantSPDX: "UNKNOWN",
			wantOK:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spdx, ok, forb := ClassifyLicenseText(tc.text)
			if spdx != tc.wantSPDX || ok != tc.wantOK || forb != tc.wantForb {
				t.Fatalf("ClassifyLicenseText = (%q, %v, %q), want (%q, %v, %q)", spdx, ok, forb, tc.wantSPDX, tc.wantOK, tc.wantForb)
			}
		})
	}
}

func TestAuditThirdPartyNoticesDriftAndForbiddenLicenses(t *testing.T) {
	baseGoMod := []byte("module example.com/demo\n\ngo 1.27.4\n\nrequire (\n\texample.com/foo v1.2.3\n\texample.com/bar v0.4.0\n)\n")
	baseTPN := []byte(strings.Join([]string{
		"THIRD-PARTY SOFTWARE NOTICES",
		"2. DIRECT GO MODULE DEPENDENCIES (go.mod)",
		"- example.com/foo v1.2.3",
		"  License: MIT",
		"3. INDIRECT GO MODULE DEPENDENCIES (go.mod)",
		"- example.com/bar v0.4.0",
		"  License: Apache-2.0",
		"4. ANDROID",
	}, "\n") + "\n")

	mods := []goModuleInfo{
		{Path: "example.com/foo", Version: "v1.2.3", Dir: "/mod/foo"},
		{Path: "example.com/bar", Version: "v0.4.0", Dir: "/mod/bar"},
	}
	compiled := map[string]bool{"example.com/foo": true, "example.com/bar": true}
	licenses := map[string]string{
		filepath.Join("/mod/foo", "LICENSE"): "MIT License\nPermission is hereby granted, free of charge...",
		filepath.Join("/mod/bar", "LICENSE"): "Apache License\nVersion 2.0, January 2004",
	}
	readStub := func(p string) ([]byte, error) {
		if v, ok := licenses[p]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}

	t.Run("clean synthetic set passes", func(t *testing.T) {
		if err := auditThirdPartyNoticesWith(baseTPN, baseGoMod, mods, compiled, readStub); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("missing module in THIRD-PARTY-NOTICES fails", func(t *testing.T) {
		dropped := []byte(strings.ReplaceAll(string(baseTPN), "- example.com/bar v0.4.0\n", ""))
		err := auditThirdPartyNoticesWith(dropped, baseGoMod, mods, compiled, readStub)
		if err == nil || !strings.Contains(err.Error(), "missing Go module example.com/bar v0.4.0") {
			t.Fatalf("expected missing module error, got: %v", err)
		}
	})

	t.Run("version drift fails", func(t *testing.T) {
		drifted := []byte(strings.ReplaceAll(string(baseTPN), "v1.2.3", "v1.2.2"))
		err := auditThirdPartyNoticesWith(drifted, baseGoMod, mods, compiled, readStub)
		if err == nil || !strings.Contains(err.Error(), "version drift for example.com/foo") {
			t.Fatalf("expected version drift error, got: %v", err)
		}
	})

	t.Run("stale notice module fails", func(t *testing.T) {
		stale := []byte(strings.ReplaceAll(string(baseTPN), "4. ANDROID", "- example.com/old v0.1.0\n4. ANDROID"))
		err := auditThirdPartyNoticesWith(stale, baseGoMod, mods, compiled, readStub)
		if err == nil || !strings.Contains(err.Error(), "stale Go module example.com/old v0.1.0") {
			t.Fatalf("expected stale module error, got: %v", err)
		}
	})

	t.Run("GPL module license fails", func(t *testing.T) {
		badRead := func(p string) ([]byte, error) {
			if p == filepath.Join("/mod/bar", "LICENSE") {
				return []byte("GNU GENERAL PUBLIC LICENSE\nVersion 3"), nil
			}
			return readStub(p)
		}
		err := auditThirdPartyNoticesWith(baseTPN, baseGoMod, mods, compiled, badRead)
		if err == nil || !strings.Contains(err.Error(), "forbidden license GPL") {
			t.Fatalf("expected forbidden GPL error, got: %v", err)
		}
	})

	t.Run("CRLF line endings fail", func(t *testing.T) {
		crlf := []byte(strings.ReplaceAll(string(baseTPN), "\n", "\r\n"))
		err := auditThirdPartyNoticesWith(crlf, baseGoMod, mods, compiled, readStub)
		if err == nil || !strings.Contains(err.Error(), "LF line endings") {
			t.Fatalf("expected LF error, got: %v", err)
		}
	})
}
