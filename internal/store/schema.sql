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
  source_ref TEXT    NULL,
  parent_id  INTEGER NULL REFERENCES folders(id),
  name       TEXT    NOT NULL,
  sort_order INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  deleted_at INTEGER NULL
);
CREATE INDEX IF NOT EXISTS idx_folders_parent  ON folders(parent_id, sort_order) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_folders_updated ON folders(updated_at);
-- source_ref 是浏览器书签节点 id，扩展同步时按它对齐；NULL 是历史导入数据。
CREATE UNIQUE INDEX IF NOT EXISTS idx_folders_source_ref ON folders(source_ref) WHERE source_ref IS NOT NULL;

-- 书签：folder_id NULL = 根层
CREATE TABLE IF NOT EXISTS links (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  uid        TEXT    NOT NULL UNIQUE,
  source_ref TEXT    NULL,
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
CREATE UNIQUE INDEX IF NOT EXISTS idx_links_source_ref ON links(source_ref) WHERE source_ref IS NOT NULL;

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

-- 扩展同步专用令牌。多终端各用一把，互不干扰：hash 存库、明文只在生成时显示一次。
CREATE TABLE IF NOT EXISTS sync_tokens (
  token_hash   TEXT PRIMARY KEY,
  name         TEXT    NOT NULL DEFAULT '默认令牌',
  created_at   INTEGER NOT NULL,
  last_used_at INTEGER NULL
);
