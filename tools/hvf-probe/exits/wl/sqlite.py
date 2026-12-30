import os, sqlite3, sys
p, n = sys.argv[1], int(sys.argv[2])
for s in ("", "-journal"):
    if os.path.exists(p + s):
        os.remove(p + s)
db = sqlite3.connect(p)
db.execute("create table t (k integer primary key, v text)")
for i in range(n):
    db.execute("insert into t values (?, ?)", (i, "v" * 100))
    db.commit()
print("rows", db.execute("select count(*) from t").fetchone()[0])
db.close()
os.remove(p)
