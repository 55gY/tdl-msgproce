# third_party

`tdl`、`tdl-core`、`tdl-extension` 为 [iyear/tdl](https://github.com/iyear/tdl) master 1ed97ab（2026-12-15，含 v0.20.4 后 15 个未发版提交）
三个模块的源码拷贝（AGPL-3.0，见根目录 LICENSE），经根目录 go.mod 的 replace 指令引用。

本地魔改补丁（升级 tdl 时需重新拷贝并重打）：
- app/forward、app/up：Options 显式参数（pool/threads/limit/delay）替代 viper 全局配置；
  进度回调透传；kv storage 可选。
- app/forward：EditFunc 回调替代 expr 表达式编辑；MediaFilter 媒体过滤；续传 checkpoint 每次记录后实时落盘（saveProgress）。
- core/forwarder：合集成员按 MediaFilter 筛选；EditFunc 对合集 caption 载体生效、单转合集成员取兄弟 caption。
