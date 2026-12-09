-- 1bookmark 数据层 schema。启动时整段执行，全部 IF NOT EXISTS，幂等。

-- 迁移版本与杂项键值（单用户，够用）
CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

-- 文件夹：邻接表，parent_id 自关联，NULL = 根层，无限级
CREATE TABLE IF NOT EXISTS folders (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  uid        TEXT    NOT NULL UNIQUE,
  parent_id  INTEGER NULL REFERENCES folders(id),
  name       TEXT    NOT NULL,
  sort_order INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  deleted_at INTEGER NULL
);
CREATE INDEX IF NOT EXISTS idx_folders_parent  ON folders(parent_id, sort_order) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_folders_updated ON folders(updated_at);

-- 书签：folder_id NULL = 根层
CREATE TABLE IF NOT EXISTS links (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  uid        TEXT    NOT NULL UNIQUE,
  folder_id  INTEGER NULL REFERENCES folders(id),
  title      TEXT    NOT NULL DEFAULT '',
  url        TEXT    NOT NULL,
  sort_order INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  deleted_at INTEGER NULL
);
CREATE INDEX IF NOT EXISTS idx_links_folder  ON links(folder_id, sort_order) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_links_updated ON links(updated_at);

-- favicon 缓存索引（阶段三启用；现在建表，避免以后迁移数据）
--
-- status 四态：
--   pending —— 已排队，等待后台抓取。页面先显示首字符图标
--   ok      —— 图标已抓到并落盘，固化进数据，之后不再刷新
--   failed  —— 重试若干次仍抓不到，永久保留首字符图标，不再重试
--   miss    —— 旧数据遗留（初版语义），等价于 failed
--
-- attempts 记录已尝试次数，达到上限即判 failed。
CREATE TABLE IF NOT EXISTS favicons (
  host           TEXT PRIMARY KEY,
  file           TEXT    NOT NULL,
  bytes          INTEGER NOT NULL,
  status         TEXT    NOT NULL,
  attempts       INTEGER NOT NULL DEFAULT 0,
  fetched_at     INTEGER NOT NULL,
  last_used_at   INTEGER NOT NULL,
  last_attempt_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_favicons_lru ON favicons(last_used_at);
CREATE INDEX IF NOT EXISTS idx_favicons_pending ON favicons(status, last_attempt_at);

-- 账户：用户名与密码都存这里。
-- 早期版本用户名是代码里的常量 admin，现在存进库里，为多用户留出余地。
-- 已有数据库升级时由 store 层补列（见 auth.go 的 ensureUsernameColumn）。
CREATE TABLE IF NOT EXISTS auth (
  id            INTEGER PRIMARY KEY CHECK (id = 1),
  username      TEXT    NOT NULL DEFAULT 'admin',
  password_hash TEXT    NOT NULL,
  updated_at    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
  token_hash TEXT PRIMARY KEY,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS login_attempts (
  ip           TEXT PRIMARY KEY,
  fail_count   INTEGER NOT NULL,
  locked_until INTEGER NULL,
  updated_at   INTEGER NOT NULL
);

-- 编辑模式的整树快照。
--
-- 进入编辑模式时拍一份，「取消」时用它把改动原样撤销回进入前的状态。
-- 按会话令牌（哈希后）存：服务重启不会丢，同一会话里进出编辑模式复用同一份。
CREATE TABLE IF NOT EXISTS edit_snapshots (
  token_hash TEXT PRIMARY KEY,
  created_at INTEGER NOT NULL,
  payload    TEXT    NOT NULL
);
