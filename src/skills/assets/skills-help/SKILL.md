---
name: skills-help
description: 如何为 Mebot 创建、修改、删除和排查技能（SKILL.md），包括目录结构、frontmatter 格式和生效时机。
---

# 管理 Mebot 技能

技能是放在技能目录里的一个文件夹，里面是 `SKILL.md`：一段给执行 agent 的任务指令。技能不会自动生效，只在任务需要时由你（worker）读取全文后照做。

## 位置

技能目录就在 Mebot 配置文件旁边：

```
<mebot 配置目录>/skills/
  my-skill/
    SKILL.md
  another-skill/
    SKILL.md
```

也可以直接放一个 `skills/xxx.md` 单文件，但推荐用文件夹，方便附带脚本和参考资料。你的任务提示里的「技能目录」就是实际路径，以那个为准。

## SKILL.md 格式

```
---
name: my-skill
description: 一句话说明什么时候该用这个技能。
---

正文：具体步骤、命令、注意事项。可以引用同目录下的其他文件，例如 `scripts/run.py`。
```

规则：

- `name` 用英文小写加连字符（kebab-case），最好和文件夹同名；不写时用文件夹名代替。
- `description` 必填、只能写一行，会出现在任务的技能列表里。写「什么时候用」，不要写「这是什么」。
- frontmatter 必须是文件最开头，用两行 `---` 包住；只支持 `key: value` 这种单行写法，不要写多行 YAML。
- 正文写给执行 agent 看：步骤、命令、路径、坑。不要写死本机绝对路径，用相对路径或在正文里说明怎么定位。
- 技能里可以直接放脚本，但脚本不会自动执行，由读取技能的 agent 自己决定怎么用。

## 创建 / 修改 / 删除

1. 新建目录：`mkdir -p <技能目录>/<name>`
2. 写入 `SKILL.md`，确认 frontmatter 合法。
3. 修改直接编辑该文件；删除就删掉整个技能目录。
4. 新技能在**下一个任务**开始时就生效，不需要重启 Mebot（每个任务开始时都会重新扫描技能目录）。

## 验证

写完用 bash 检查：

```
ls -R <技能目录>
sed -n '1,6p' <技能目录>/<name>/SKILL.md
```

如果新技能没有出现在下一个任务的列表里，通常是这几个原因：frontmatter 不在文件开头、缺 `description`、`description` 为空、文件不是 `.md`，或者目录名/文件读不出来。

## 内置技能

`skills-help` 和 `mebot-mods` 是随 Mebot 附带的。删掉它们，下次启动会自动重新生成；要定制就新建自己的技能，不要改内置的这两个。
