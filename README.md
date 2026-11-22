GoGetJob/
  cmd/gogetjob/main.go     ← 程序入口，只负责组装
  internal/
    source/                ← JobSource 接口 + greenhouse / lever / ashby
    store/                 ← SQLite 读写
    poller/                ← 定时抓取 + worker pool
    match/                 ← 硬过滤 + LLM 打分
    notify/                ← Telegram
    web/                   ← htmx 页面
  migrations/              ← 建表的 SQL
  data/companies.yaml      ← 公司清单
  profile/                 ← 你的硬条件、“我想要什么”、故事库