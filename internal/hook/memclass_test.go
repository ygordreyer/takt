package hook

import "testing"

func TestClassifyMemory(t *testing.T) {
	for _, c := range []struct {
		cmd   string
		class MemClass
		kind  string
	}{
		{"pytest tests/test_a.py", MemLight, "pytest (few files)"},
		{"cd app && python3 -m pytest -q tests/test_a.py::test_one | tail -5", MemLight, "pytest (few files)"},
		{"python3 -m unittest test_a.py", MemLight, "unittest (few files)"},
		{"uv run pytest tests/test_a.py", MemLight, "pytest (few files)"},
		{"npx vitest run src/a.test.ts", MemLight, "vitest (few files)"},
		{"pytest", MemUnknown, "pytest"},
		{"pytest tests/", MemUnknown, "pytest"},
		{"pytest tests/*.py", MemUnknown, "pytest"},
		{"go test ./internal/sched", MemLight, "go test (few packages)"},
		{"go test ./...", MemUnknown, "go test"},
		{"node --test a.test.mjs", MemLight, "node test (few files)"},
		{"eslint .", MemLight, "eslint"},
		{"ruff check src", MemLight, "ruff check"},
		{"sips -Z 200 a.png", MemLight, "sips"},
		{"sleep 1; echo done", MemLight, ""},
		{"python3 art.py --all", MemUnknown, "python3 art.py"},
		{"python3 -c 'print(1)'", MemUnknown, "python3 -c " + shortHash("print(1)")},
		{"bash -lc 'python3 art.py'", MemUnknown, "python3 art.py"},
		{"bash build.sh", MemUnknown, "bash build.sh"},
		{"npm run build", MemUnknown, "npm run build"},
		{"pytest a.py && python3 train.py", MemUnknown, "pytest (few files) + python3 train.py"},
		{"pytest $(git ls-files '*.py')", MemUnknown, ""},
		{"xcodebuild -scheme App build", MemHeavy, "xcodebuild"},
		{"xcrun xcodebuild -scheme App", MemHeavy, "xcodebuild"},
		{"./gradlew assembleDebug", MemHeavy, "gradlew assembleDebug"},
		{"pg_restore -d db dump", MemHeavy, "pg_restore"},
		{"docker build .", MemHeavy, "docker build"},
		{"docker ps", MemUnknown, "docker ps"},
		{"/Applications/Unity/Unity.app/Contents/MacOS/Unity -batchmode", MemHeavy, "unity"},
		{`"C:\Program Files\Editor\Unity.exe" -batchmode`, MemHeavy, "unity"},
		{"eslint . && ninja -C out", MemHeavy, "eslint + ninja"},
		{"", MemUnknown, ""},
	} {
		class, kind := ClassifyMemory(c.cmd, nil, nil)
		if class != c.class || (kind != c.kind && c.cmd != "pytest $(git ls-files '*.py')") {
			t.Errorf("%q: %q %q, want %q %q", c.cmd, class, kind, c.class, c.kind)
		}
	}
	if class, _ := ClassifyMemory("npm run lint", []string{"npm run lint"}, nil); class != MemLight {
		t.Errorf("an extra light family is %q", class)
	}
	for _, cmd := range []string{"python3 tools/art.py --all", "bash ./art.py"} {
		if class, _ := ClassifyMemory(cmd, []string{"python3 art.py", "bash art.py"}, nil); class != MemLight {
			t.Errorf("%q, named light, is %q", cmd, class)
		}
	}
	if class, _ := ClassifyMemory("eslint .", nil, []string{"eslint"}); class != MemHeavy {
		t.Errorf("an extra heavy family is %q", class)
	}
}
