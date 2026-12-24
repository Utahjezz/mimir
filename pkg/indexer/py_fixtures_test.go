package indexer

import "testing"

func TestFindCallers_PytestFixtures(t *testing.T) {
	files := map[string]string{
		"tests/conftest.py": `import pytest
@pytest.fixture
def client(): pass
@pytest.fixture(name="db", scope="session")
def _db(client): pass
def helper(): pass
`,
		"tests/test_a.py": `import pytest
def test_one(client, tmp_path): pass
async def test_db(db: object): pass
@pytest.mark.parametrize("client, x", [(1, 2)])
def test_given(client, x): pass
@pytest.mark.usefixtures("client")
def test_marked(helper, *db): pass
def not_a_test(client): pass
def test_v(request): request.getfixturevalue("client")
`,
		"tests/api/conftest.py":   "import pytest\n@pytest.fixture()\ndef client(client): pass\n",
		"tests/api/test_b.py":     "def test_two(client, db): pass\n",
		"tests/own/test_c.py":     "import pytest\n@pytest.fixture\ndef client(): pass\ndef test_three(client): pass\n",
		"tests/cls/test_d.py":     "import pytest\nclass Base:\n    @pytest.fixture\n    def client(self, client): pass\nclass TestX(Base):\n    def test_four(self, client): pass\ndef test_five(client): pass\n",
		"tests/shared.py":         "import pytest\n@pytest.fixture\ndef user(): pass\n",
		"tests/star/conftest.py":  "from tests.shared import *\n",
		"tests/star/test_e.py":    "def test_six(user): pass\n",
		"tests/named/conftest.py": "from tests.shared import user\n",
		"tests/named/test_f.py":   "def test_seven(user): pass\n",
		"tests/plugin/test_g.py":  "def test_eight(user): pass\n",
	}
	expectList(t, "client", pyCallers(t, files, "client", "tests/conftest.py"),
		"tests/api/conftest.py:3", "tests/cls/test_d.py:4", "tests/cls/test_d.py:7", "tests/conftest.py:5",
		"tests/test_a.py:2", "tests/test_a.py:6", "tests/test_a.py:9")
	expectList(t, "api client", pyCallers(t, files, "client", "tests/api/conftest.py"), "tests/api/test_b.py:1")
	expectList(t, "own client", pyCallers(t, files, "client", "tests/own/test_c.py"), "tests/own/test_c.py:4")
	expectList(t, "class client", pyCallers(t, files, "client", "tests/cls/test_d.py"), "tests/cls/test_d.py:6")
	expectList(t, "db", pyCallers(t, files, "_db"), "tests/api/test_b.py:1", "tests/test_a.py:3")
	expectList(t, "user", pyCallers(t, files, "user"),
		"tests/named/test_f.py:1", "tests/plugin/test_g.py:1?", "tests/star/test_e.py:1")
	expectList(t, "helper", pyCallers(t, files, "helper"))
}

func TestAnalyzeDiff_PytestFixtures(t *testing.T) {
	const tests = "def test_login(client): pass\ndef test_other(): pass\ndef test_db(db): pass\n"
	got := diffImpact(t,
		map[string]string{
			"app.py":        "def connect():\n    return 1\n",
			"conftest.py":   "import pytest\nfrom app import connect\n@pytest.fixture\ndef client():\n    return connect()\n@pytest.fixture\ndef db():\n    pass\n",
			"tests/test.py": "",
			"test_app.py":   tests,
		},
		map[string]string{
			"app.py":        "def connect():\n    return 2\n",
			"conftest.py":   "import pytest\nfrom app import connect\n@pytest.fixture\ndef client():\n    return connect()\n",
			"tests/test.py": "",
			"test_app.py":   tests,
		}, false)
	expectList(t, "changed", changedNames(got), "deleted db", "modified connect")
	expectList(t, "broken", brokenCalls(got), "test_app.py:3 db")
	expectList(t, "affected", affectedNames(got), "1 client via connect", "2 test_login via connect")
}
