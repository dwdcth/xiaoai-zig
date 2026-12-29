package admin

const adminHTML = `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Yinxiang 服务端管理台</title>
  <style>
    :root {
      --bg: #f4f6f9;
      --card: #ffffff;
      --line: #e2e8f0;
      --text: #182230;
      --muted: #64748b;
      --primary: #2563eb;
      --primary-hover: #1d4ed8;
      --danger: #dc2626;
      --ok: #059669;
      --warn: #d97706;
    }
    * { box-sizing: border-box; }
    body { margin: 0; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", sans-serif; background: var(--bg); color: var(--text); }
    main { max-width: 1220px; margin: 0 auto; padding: 20px; }
    header { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 12px; margin-bottom: 16px; }
    h1 { margin: 0; font-size: 22px; }
    .subtitle { margin: 4px 0 0; color: var(--muted); font-size: 13px; }
    .badges { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; }
    .badge { padding: 4px 10px; border-radius: 999px; font-size: 12px; background: #e2e8f0; color: #334155; font-weight: 600; }
    .badge.ok { background: #d1fae5; color: #065f46; }
    .badge.off { background: #fee2e2; color: #991b1b; }
    .badge.warn { background: #fef3c7; color: #92400e; }
    nav.tabs { display: flex; gap: 8px; flex-wrap: wrap; margin-bottom: 16px; }
    nav.tabs button { padding: 8px 16px; border: 1px solid var(--line); border-radius: 8px; background: var(--card); color: var(--text); font-weight: 600; cursor: pointer; }
    nav.tabs button.active { background: var(--primary); color: #fff; border-color: var(--primary); }
    section.panel { display: none; }
    section.panel.active { display: block; }
    .card { background: var(--card); border: 1px solid var(--line); border-radius: 12px; padding: 16px; margin-bottom: 16px; box-shadow: 0 1px 2px rgba(15, 23, 42, .04); }
    .card h2 { margin: 0 0 10px; font-size: 16px; }
    .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 12px; margin-bottom: 16px; }
    .stat { background: var(--card); border: 1px solid var(--line); border-radius: 10px; padding: 12px 14px; }
    .stat .k { color: var(--muted); font-size: 12px; }
    .stat .v { font-size: 18px; font-weight: 700; margin-top: 4px; word-break: break-all; }
    textarea, input, select { width: 100%; padding: 8px 10px; border: 1px solid #cbd5e1; border-radius: 8px; font: inherit; background: #fff; color: var(--text); }
    textarea.mono { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 13px; line-height: 1.5; min-height: 360px; }
    textarea.mono.sm { min-height: 160px; }
    .row { display: flex; flex-wrap: wrap; gap: 10px; align-items: flex-end; }
    .row > .field { flex: 1 1 180px; }
    .checks { display: flex; flex-wrap: wrap; gap: 14px; padding: 6px 0 12px; }
    .checks label { display: inline-flex; align-items: center; gap: 6px; margin: 0; font-size: 13px; color: var(--text); cursor: pointer; }
    .checks input[type="checkbox"] { width: auto; margin: 0; }
    label { display: block; font-size: 12px; color: var(--muted); margin-bottom: 4px; font-weight: 600; }
    button.btn, a.btn { display: inline-block; padding: 8px 14px; border: 0; border-radius: 8px; background: var(--primary); color: #fff; font-weight: 600; cursor: pointer; text-decoration: none; font-size: 14px; }
    button.btn:hover, a.btn:hover { background: var(--primary-hover); }
    button.btn.secondary, a.btn.secondary { background: #e2e8f0; color: #1e293b; }
    button.btn.danger { background: var(--danger); }
    button.btn.sm, a.btn.sm { padding: 4px 10px; font-size: 12px; }
    button.btn:disabled { opacity: .6; cursor: not-allowed; }
    .status { margin-top: 8px; font-size: 13px; white-space: pre-wrap; }
    .status.ok { color: var(--ok); }
    .status.err { color: var(--danger); }
    .readonly-box { background: #f8fafc; border: 1px dashed #cbd5e1; border-radius: 8px; padding: 10px 12px; font-size: 12px; color: #475569; white-space: pre-wrap; line-height: 1.5; }
    .split { display: grid; grid-template-columns: 280px 1fr; gap: 14px; }
    @media (max-width: 820px) { .split { grid-template-columns: 1fr; } }
    .list-item { border: 1px solid var(--line); border-radius: 8px; padding: 9px 10px; margin-bottom: 8px; cursor: pointer; background: #fff; }
    .list-item.active { border-color: var(--primary); background: #eff6ff; }
    .list-item .title { font-weight: 700; font-size: 13px; display: flex; justify-content: space-between; align-items: center; gap: 6px; }
    .list-item .desc { font-size: 12px; color: var(--muted); margin-top: 3px; word-break: break-word; }
    table { width: 100%; border-collapse: collapse; font-size: 13px; }
    th, td { text-align: left; padding: 8px 10px; border-bottom: 1px solid var(--line); vertical-align: top; word-break: break-word; }
    th { color: var(--muted); font-weight: 600; background: #f8fafc; }
    .role { display: inline-block; padding: 2px 7px; border-radius: 6px; font-size: 11px; font-weight: 700; }
    .role.user { background: #dbeafe; color: #1e40af; }
    .role.assistant { background: #dcfce7; color: #166534; }
    .table-wrap { overflow-x: auto; }
    .empty { color: var(--muted); padding: 12px 0; font-size: 13px; }
  </style>
</head>
<body>
<main>
  <header>
    <div>
      <h1>Yinxiang 服务端管理台</h1>
      <p class="subtitle">全参数热更新 · 人设与成员画像 · 技能与扩展中心 · 记忆与会话</p>
    </div>
    <div class="badges">
      <span id="connBadge" class="badge off">设备未连接</span>
      <a id="speakerWebLink" class="btn secondary sm" href="#" target="_blank" rel="noopener" style="display:none;">音箱控制台 :8080 ↗</a>
      <span id="llmBadge" class="badge">LLM: -</span>
      <button id="refreshAllBtn" class="btn secondary sm" type="button">刷新状态</button>
    </div>
  </header>

  <div class="grid">
    <div class="stat"><div class="k">设备播放状态</div><div class="v" id="stDevice">-</div></div>
    <div class="stat"><div class="k">说话人数 / 记忆条数</div><div class="v" id="stMem">-</div></div>
    <div class="stat"><div class="k">会话记录 / 映射数</div><div class="v" id="stMsg">-</div></div>
    <div class="stat"><div class="k">音乐库 / 队列</div><div class="v" id="stMusic">-</div></div>
  </div>

  <nav class="tabs">
    <button type="button" class="active" data-tab="config">配置热更新</button>
    <button type="button" data-tab="persona">人设与成员画像</button>
    <button type="button" data-tab="plugins">技能与扩展中心</button>
    <button type="button" data-tab="memory">记忆查看</button>
    <button type="button" data-tab="sessions">会话记录</button>
  </nav>

  <section id="tab-config" class="panel active">
    <div class="card">
      <h2>Eino 智能体策略、内置技能开关与第 0 层反射口令（热更新）</h2>
      <p class="subtitle" style="margin-bottom:10px;">全部保存后写回 config.yaml 并即时热生效；反射口令留空自动回退默认短词。</p>
      <div class="grid" style="grid-template-columns:repeat(auto-fit,minmax(195px,1fr));margin-bottom:10px;">
        <div class="field"><label for="agMaxTok">语音回复上限 voice_max_tokens</label><input id="agMaxTok" type="number" min="50" max="4096" step="10"></div>
        <div class="field"><label for="agFailCool">降级冷却秒 failover_cooldown_sec</label><input id="agFailCool" type="number" min="1" max="600" step="1"></div>
        <div class="field"><label for="agMaxFullTools">工具裁剪阈值 max_full_tools</label><input id="agMaxFullTools" type="number" min="1" max="64" step="1"></div>
        <div class="field"><label for="agCompactMsgs">摘要压缩条数 compact_max_messages</label><input id="agCompactMsgs" type="number" min="4" max="100" step="1"></div>
        <div class="field"><label for="agCompactChars">摘要压缩字符 compact_max_chars</label><input id="agCompactChars" type="number" min="500" max="20000" step="100"></div>
        <div class="field"><label for="agWaitCueMs">等待提示音 slow_wait_cue_ms (0=禁用)</label><input id="agWaitCueMs" type="number" min="0" max="10000" step="100"></div>
        <div class="field"><label for="agMusicWinSec">音乐续播窗口 music_resume_window_sec</label><input id="agMusicWinSec" type="number" min="0" max="600" step="5"></div>
      </div>
      <div class="row" style="margin-bottom:8px;">
        <div class="field"><label for="agCotFallback">CoT 泄漏兜底话术 cot_leak_fallback（留空用默认）</label><input id="agCotFallback" placeholder="抱歉，我刚才没组织好语言，你可以再说一遍吗？"></div>
        <div class="field"><label for="agPromiseFallback">虚假点歌兜底话术 ungrounded_promise_fallback（留空用默认）</label><input id="agPromiseFallback" placeholder="没听清你想听什么，可以再说一遍吗？"></div>
      </div>
      <label>内置技能独立开关</label>
      <div class="checks">
        <label><input id="agEnMusic" type="checkbox"> 音乐技能 (music)</label>
        <label><input id="agEnWeather" type="checkbox"> 天气技能 (weather)</label>
        <label><input id="agEnReminder" type="checkbox"> 定时提醒 (reminder)</label>
        <label><input id="agEnMemory" type="checkbox"> 长期记忆 (memory)</label>
        <label><input id="agEnWeb" type="checkbox"> 联网/百科 (web)</label>
      </div>
      <label style="margin-bottom:6px;">第 0 层零歧义反射短口令表（逗号或换行分隔，留空自动回退默认）</label>
      <div id="reflexGrid" class="grid" style="grid-template-columns:repeat(auto-fit,minmax(220px,1fr));margin-bottom:10px;"></div>
      <div class="row">
        <button id="saveAgentTuningBtn" class="btn" type="button">保存智能体策略与反射口令并热生效</button>
      </div>
      <div id="agentTuningStatus" class="status"></div>
    </div>

    <div class="card">
      <h2>语音断句（VAD）、防抢切与防偷听参数（热更新，保存即刻生效）</h2>
      <p class="subtitle" style="margin-bottom:10px;">控制句尾停顿判停、长句快切、自适应底噪门限、未说完短句合并等待、播报打断与追问窗防偷听护栏。</p>
      <div class="grid" style="grid-template-columns:repeat(auto-fit,minmax(195px,1fr));margin-bottom:10px;">
        <div class="field"><label for="asrSilenceMs">句尾判停 silence_ms (ms)</label><input id="asrSilenceMs" type="number" min="200" max="4000" step="50"></div>
        <div class="field"><label for="asrFastCutMs">长句快切 fast_cut_silence_ms (0=禁用)</label><input id="asrFastCutMs" type="number" min="0" max="4000" step="50"></div>
        <div class="field"><label for="asrIncompleteHoldMs">未说完等待 incomplete_hold_ms (0=禁用)</label><input id="asrIncompleteHoldMs" type="number" min="0" max="5000" step="100"></div>
        <div class="field"><label for="asrRmsThresh">起音门限 rms_threshold</label><input id="asrRmsThresh" type="number" min="0.001" max="0.5" step="0.001"></div>
        <div class="field"><label for="asrHoldRatio">句中保持比例 hold_rms_ratio</label><input id="asrHoldRatio" type="number" min="0.25" max="0.95" step="0.05"></div>
        <div class="field"><label for="asrAdaptiveMult">自适应底噪倍数 adaptive_noise_mult</label><input id="asrAdaptiveMult" type="number" min="1.0" max="5.0" step="0.05"></div>
        <div class="field"><label for="asrAdaptiveCap">自适应底噪上限 adaptive_noise_cap</label><input id="asrAdaptiveCap" type="number" min="0.01" max="0.2" step="0.005"></div>
        <div class="field"><label for="asrMinSpeechMs">最短语音 min_speech_ms (ms)</label><input id="asrMinSpeechMs" type="number" min="80" max="2000" step="20"></div>
        <div class="field"><label for="asrMaxUttMs">最长录音 max_utterance_ms (ms)</label><input id="asrMaxUttMs" type="number" min="2000" max="30000" step="500"></div>
        <div class="field"><label for="asrPreRollMs">起音预卷 pre_roll_ms (ms)</label><input id="asrPreRollMs" type="number" min="0" max="1500" step="20"></div>
        <div class="field"><label for="asrWakeWinSec">追问收音窗 wake_window_sec (s)</label><input id="asrWakeWinSec" type="number" min="0" max="60" step="1"></div>
        <div class="field"><label for="asrKwsSuppressMs">唤醒抑制 kws_suppress_ms (ms)</label><input id="asrKwsSuppressMs" type="number" min="0" max="3000" step="50"></div>
        <div class="field"><label for="asrPlaybackDrainMs">播歌排空抑制 kws_playback_drain_ms (ms)</label><input id="asrPlaybackDrainMs" type="number" min="0" max="3000" step="20"></div>
        <div class="field"><label for="asrBargeIn">播报打断 barge_in_enabled</label><select id="asrBargeIn"><option value="true">开启</option><option value="false">关闭</option></select></div>
        <div class="field"><label for="asrBargeInRms">打断门限 barge_in_rms_threshold</label><input id="asrBargeInRms" type="number" min="0.005" max="0.5" step="0.005"></div>
        <div class="field"><label for="asrBargeInMinMs">打断最短语音 barge_in_min_speech_ms (ms)</label><input id="asrBargeInMinMs" type="number" min="80" max="2000" step="20"></div>
        <div class="field"><label for="asrFollowUpDropMs">追问触顶丢弃 follow_up_max_utterance_drop_ms (0=禁用)</label><input id="asrFollowUpDropMs" type="number" min="0" max="30000" step="500"></div>
        <div class="field"><label for="asrMaxClarify">反问续窗上限 max_clarify_extends (次)</label><input id="asrMaxClarify" type="number" min="0" max="5" step="1"></div>
      </div>
      <div class="field" style="margin-bottom:10px;">
        <label for="asrIncompletePhrases">未说完悬空词表 (incomplete_phrases，逗号或换行分隔，留空回退默认)</label>
        <textarea id="asrIncompletePhrases" rows="3" placeholder="播放这个, 播放那个, 帮我放, 我想听, 来一首"></textarea>
      </div>
      <div class="row">
        <button id="saveAsrTuningBtn" class="btn" type="button">保存 VAD 与防抢切参数并实时生效</button>
      </div>
      <div id="asrTuningStatus" class="status"></div>
    </div>

    <div class="card">
      <h2>唤醒与前缀容错词（热更新，保存即刻生效）</h2>
      <p class="subtitle" style="margin-bottom:10px;">每组词支持中文/英文逗号或换行分隔，留空自动回退默认值。</p>
      <div class="grid" style="grid-template-columns:repeat(auto-fit,minmax(240px,1fr));margin-bottom:10px;">
        <div class="field"><label for="wkEchoes">回声过滤词 (wake_prompt_echoes)</label><textarea id="wkEchoes" rows="3"></textarea></div>
        <div class="field"><label for="wkPrefixes">标准唤醒前缀 (wake_prefix_tokens)</label><textarea id="wkPrefixes" rows="3"></textarea></div>
        <div class="field"><label for="wkNear">近音误识别前缀 (near_wake_prefixes)</label><textarea id="wkNear" rows="3"></textarea></div>
        <div class="field"><label for="wkVerbs">前缀后接动作动词 (prompt_verb_prefixes)</label><textarea id="wkVerbs" rows="3"></textarea></div>
      </div>
      <div class="row">
        <button id="saveWakeWordsBtn" class="btn" type="button">保存容错词并实时生效</button>
      </div>
      <div id="wakeWordsStatus" class="status"></div>
    </div>

    <div class="card">
      <h2>YAML 配置编辑器 <span id="configPath" style="font-weight:400;color:#64748b;font-size:12px;"></span></h2>
      <textarea id="configText" class="mono" spellcheck="false"></textarea>
      <div class="row" style="margin-top:10px;">
        <button id="saveCfgBtn" class="btn" type="button">保存并热更新</button>
        <button id="reloadCfgBtn" class="btn secondary" type="button">重新读取磁盘</button>
      </div>
      <div id="configStatus" class="status"></div>
    </div>

    <div class="card">
      <h2>快速 TTS 播报测试</h2>
      <div class="row">
        <div class="field"><label for="ttsText">播报文本</label><input id="ttsText" placeholder="输入要让音箱播报的文字"></div>
        <button id="ttsBtn" class="btn" type="button">发送到音箱</button>
      </div>
      <div id="ttsStatus" class="status"></div>
    </div>
  </section>

  <section id="tab-persona" class="panel">
    <div class="card">
      <h2>核心人设 soul.md <span id="soulPath" style="font-weight:400;color:#64748b;font-size:12px;"></span></h2>
      <textarea id="soulText" class="mono sm" spellcheck="false"></textarea>
      <div class="row" style="margin-top:10px;">
        <button id="saveSoulBtn" class="btn" type="button">保存人设（下一轮生效）</button>
        <button id="reloadSoulBtn" class="btn secondary" type="button">重新读取</button>
      </div>
      <div id="soulStatus" class="status"></div>
      <label style="margin-top:12px;">底部不可覆盖的语音安全铁律（只读预览）</label>
      <div id="soulTailAnchor" class="readonly-box"></div>
    </div>

    <div class="card">
      <h2>家庭成员画像（data/users/&lt;speaker_id&gt;.md）</h2>
      <div class="split">
        <div>
          <div class="row" style="margin-bottom:8px;">
            <button id="newProfileBtn" class="btn sm" type="button">新建成员画像</button>
            <button id="reloadProfilesBtn" class="btn secondary sm" type="button">刷新列表</button>
          </div>
          <div id="profileList"></div>
          <div id="profileEmpty" class="empty"></div>
        </div>
        <div>
          <div class="field" style="margin-bottom:8px;">
            <label for="profileSpeaker">成员标识 speaker_id（仅允许中文/字母/数字/_/-）</label>
            <input id="profileSpeaker" placeholder="例如：default / dad / kid / 爷爷">
          </div>
          <div class="field" style="margin-bottom:8px;">
            <label for="profileContent">画像 Markdown 内容</label>
            <textarea id="profileContent" class="mono sm" placeholder="# 爷爷&#10;&#10;- 喜欢听京剧和天气预报，说话慢一点"></textarea>
          </div>
          <div class="row">
            <button id="saveProfileBtn" class="btn" type="button">保存成员画像</button>
            <button id="delProfileBtn" class="btn danger" type="button">删除该画像</button>
          </div>
          <div id="profileStatus" class="status"></div>
        </div>
      </div>
    </div>
  </section>

  <section id="tab-plugins" class="panel">
    <div class="card">
      <h2>当前生效技能（内置 + 外部扩展）</h2>
      <div id="skillsList" class="badges"></div>
    </div>

    <div class="card">
      <h2>外部脚本技能中心 <span id="extSkillsDir" style="font-weight:400;color:#64748b;font-size:12px;"></span></h2>
      <p class="subtitle" style="margin-bottom:10px;">免编译新增/编辑/启停并一键调试外部 JSON-Lines 脚本插件；保存后自动触发 ReloadExternalSkills 即刻热生效。</p>
      <div class="split">
        <div>
          <div class="row" style="margin-bottom:8px;">
            <button id="newExtBtn" class="btn sm" type="button">新建技能</button>
            <button id="reloadExtBtn" class="btn secondary sm" type="button">刷新列表</button>
          </div>
          <div id="extSkillList"></div>
          <div id="extSkillEmpty" class="empty"></div>
        </div>
        <div>
          <div class="row" style="margin-bottom:8px;">
            <div class="field"><label for="extName">技能名（^[a-z0-9][a-z0-9_-]{0,39}$）</label><input id="extName" placeholder="例如：device_health"></div>
            <div class="field"><label for="extScriptName">单层入口脚本文件名（如 run.py / run.sh）</label><input id="extScriptName" placeholder="run.py"></div>
          </div>
          <div class="field" style="margin-bottom:8px;">
            <label for="extSpecJson">skill.json（包含 enabled / description / command / parameters）</label>
            <textarea id="extSpecJson" class="mono sm" spellcheck="false"></textarea>
          </div>
          <div class="field" style="margin-bottom:8px;">
            <label for="extSkillMd">SKILL.md（给大模型看的技能使用准则）</label>
            <textarea id="extSkillMd" class="mono sm" style="min-height:110px;" spellcheck="false"></textarea>
          </div>
          <div class="field" style="margin-bottom:8px;">
            <label for="extScriptContent">入口脚本内容（保存自动赋予 0755 可执行权限）</label>
            <textarea id="extScriptContent" class="mono sm" spellcheck="false"></textarea>
          </div>
          <div class="row" style="margin-bottom:10px;">
            <button id="saveExtBtn" class="btn" type="button">保存技能并立即热重载</button>
          </div>
          <div id="extSaveStatus" class="status"></div>
          <hr style="border:0;border-top:1px solid var(--line);margin:14px 0;">
          <div class="row">
            <div class="field"><label for="extTestArgs">一键测试参数 JSON（args）</label><input id="extTestArgs" value="{}"></div>
            <button id="testExtBtn" class="btn secondary" type="button">运行测试</button>
          </div>
          <div id="extTestResult" class="status"></div>
        </div>
      </div>
    </div>

    <div class="card">
      <h2>音乐模块状态</h2>
      <div id="musicInfo" class="status"></div>
    </div>
    <div class="card">
      <h2>天气技能配置</h2>
      <div id="weatherInfo" class="status"></div>
      <div class="row" style="margin-top:10px;align-items:flex-end;">
        <label style="display:flex;align-items:center;gap:6px;margin-bottom:8px;"><input id="wEnabled" type="checkbox"> 启用天气技能</label>
        <div class="field"><label for="wDefaultCity">默认城市 (default_city)</label><input id="wDefaultCity" placeholder="例如：北京 / 上海 / 深圳 / 杭州"></div>
        <div class="field" style="max-width:160px;"><label for="wTimeoutSec">查询超时 (秒)</label><input id="wTimeoutSec" type="number" min="1" max="60"></div>
        <button id="saveWeatherBtn" class="btn" type="button">保存天气配置</button>
      </div>
      <div id="weatherSaveStatus" class="status"></div>
    </div>
  </section>

  <section id="tab-memory" class="panel">
    <div class="card">
      <h2>新增 / 更新说话人记忆</h2>
      <div class="row">
        <div class="field"><label for="memSpeaker">说话人 (speaker_id)</label><input id="memSpeaker" placeholder="default / mom / kid"></div>
        <div class="field"><label for="memKey">键 (fact_key)</label><input id="memKey" placeholder="favorite / name / city"></div>
        <div class="field"><label for="memVal">内容 (fact_value)</label><input id="memVal" placeholder="例如：周杰伦"></div>
        <button id="addMemBtn" class="btn" type="button">保存记忆</button>
      </div>
      <div id="memFormStatus" class="status"></div>
    </div>
    <div class="card">
      <div class="row" style="margin-bottom:10px;">
        <div class="field" style="max-width:260px;">
          <label for="memFilter">按说话人筛选</label>
          <input id="memFilter" placeholder="留空查看全部">
        </div>
        <button id="loadMemBtn" class="btn secondary" type="button">查询</button>
      </div>
      <div class="table-wrap">
        <table>
          <thead><tr><th>ID</th><th>说话人</th><th>键</th><th>内容</th><th>来源</th><th>更新时间</th><th>操作</th></tr></thead>
          <tbody id="memRows"></tbody>
        </table>
      </div>
      <div id="memEmpty" class="empty"></div>
    </div>
  </section>

  <section id="tab-sessions" class="panel">
    <div class="card">
      <h2>说话人 Session ↔ Agent Conversation 映射</h2>
      <div class="table-wrap">
        <table>
          <thead><tr><th>session_key</th><th>speaker_id</th><th>conversation_id</th><th>更新时间</th><th>操作</th></tr></thead>
          <tbody id="sessRows"></tbody>
        </table>
      </div>
      <div id="sessEmpty" class="empty"></div>
    </div>
    <div class="card">
      <div class="row" style="margin-bottom:10px;">
        <div class="field" style="max-width:240px;">
          <label for="msgSpeaker">说话人筛选</label>
          <input id="msgSpeaker" placeholder="留空查看全部">
        </div>
        <button id="loadMsgBtn" class="btn secondary" type="button">查询记录</button>
        <button id="clearMsgBtn" class="btn danger" type="button">清空该说话人历史</button>
      </div>
      <div class="table-wrap">
        <table>
          <thead><tr><th>时间</th><th>说话人</th><th>角色</th><th>内容</th><th>Provider</th></tr></thead>
          <tbody id="msgRows"></tbody>
        </table>
      </div>
      <div id="msgEmpty" class="empty"></div>
    </div>
  </section>
</main>
<script>
const $ = (id) => document.getElementById(id);
const REFLEX_LABELS = {
  pause: '暂停 (pause)',
  resume: '继续 (resume)',
  stop: '停止 (stop)',
  next: '下一首 (next)',
  prev: '上一首 (prev)',
  next_episode: '下一集 (next_episode)',
  prev_episode: '上一集 (prev_episode)',
  volume_up: '大点声 (volume_up)',
  volume_down: '小点声 (volume_down)',
  switch_variant: '换一首 (switch_variant)'
};
let reflexOrder = Object.keys(REFLEX_LABELS);
let extSkillsCache = [];
let profilesCache = [];

function setStatus(el, msg, ok = true) {
  el.textContent = msg || '';
  el.className = 'status ' + (ok ? 'ok' : 'err');
}

function fmtTime(s) {
  if (!s) return '-';
  const d = new Date(s);
  return isNaN(d.getTime()) ? s : d.toLocaleString('zh-CN');
}

async function api(url, opts = {}) {
  const res = await fetch(url, { credentials: 'same-origin', ...opts });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || data.message || ('HTTP ' + res.status));
  return data;
}

function makeCell(text, cls) {
  const td = document.createElement('td');
  if (cls) td.className = cls;
  td.textContent = text == null ? '' : String(text);
  return td;
}

function parseWordList(raw) {
  return (raw || '').split(/[,，\n\r]+/).map((s) => s.trim()).filter(Boolean);
}

function renderReflexInputs(cmds) {
  const grid = $('reflexGrid');
  grid.innerHTML = '';
  reflexOrder.forEach((act) => {
    const field = document.createElement('div');
    field.className = 'field';
    const lab = document.createElement('label');
    lab.setAttribute('for', 'rx_' + act);
    lab.textContent = REFLEX_LABELS[act] || act;
    const inp = document.createElement('input');
    inp.id = 'rx_' + act;
    inp.value = ((cmds && cmds[act]) || []).join(', ');
    field.appendChild(lab);
    field.appendChild(inp);
    grid.appendChild(field);
  });
}

async function loadStatus() {
  try {
    const s = await api('/admin/api/status');
    const conn = $('connBadge');
    conn.textContent = s.connected ? '设备已连接' : '设备未连接';
    conn.className = 'badge ' + (s.connected ? 'ok' : 'off');
    const link = $('speakerWebLink');
    if (s.device_ip) {
      link.href = 'http://' + s.device_ip + ':8080/';
      link.textContent = '音箱控制台 ' + s.device_ip + ':8080 ↗';
      link.style.display = 'inline-block';
    } else {
      link.style.display = 'none';
    }
    const p = s.provider || {};
    $('llmBadge').textContent = 'LLM: ' + (p.name || '-') + (p.model ? ' / ' + p.model : '');
    $('stDevice').textContent = s.device_status || 'idle';
    const m = s.memory || {};
    $('stMem').textContent = m.enabled ? ((m.speakers || 0) + ' / ' + (m.facts || 0)) : '未启用';
    $('stMsg').textContent = m.enabled ? ((m.messages || 0) + ' / ' + (m.sessions || 0)) : '未启用';
    const mu = s.music || {};
    $('stMusic').textContent = mu.enabled ? ((mu.indexed_count || 0) + ' 首 / 队列 ' + (mu.queue_len || 0)) : '未启用';

    const skillsEl = $('skillsList');
    skillsEl.innerHTML = '';
    (s.skills || []).forEach((name) => {
      const span = document.createElement('span');
      span.className = 'badge ok';
      span.textContent = name;
      skillsEl.appendChild(span);
    });
    $('musicInfo').textContent = mu.enabled
      ? ('播放中: ' + (mu.playing ? '是' : '否') + ' | 暂停: ' + (mu.paused ? '是' : '否') +
         ' | 模式: ' + (mu.mode || '-') + ' | 当前曲: ' + (mu.current_song || '-') +
         ' | HTTP: ' + (mu.base_url || '-'))
      : 'music.enabled = false';
    const w = s.weather || {};
    $('weatherInfo').textContent = w.enabled
      ? ('已启用 | 默认城市: ' + (w.default_city || '北京') + ' | 超时: ' + (w.timeout_sec || 8) + 's')
      : '已禁用';
  } catch (e) {
    setStatus($('configStatus'), '获取状态失败: ' + e.message, false);
  }
}

function fillAgentTuning(data) {
  const a = data.agent_tuning || {};
  $('agMaxTok').value = a.voice_max_tokens != null ? a.voice_max_tokens : 350;
  $('agFailCool').value = a.failover_cooldown_sec != null ? a.failover_cooldown_sec : 30;
  $('agMaxFullTools').value = a.max_full_tools != null ? a.max_full_tools : 16;
  $('agCompactMsgs').value = a.compact_max_messages != null ? a.compact_max_messages : 14;
  $('agCompactChars').value = a.compact_max_chars != null ? a.compact_max_chars : 3500;
  $('agWaitCueMs').value = a.slow_wait_cue_ms != null ? a.slow_wait_cue_ms : 1200;
  $('agMusicWinSec').value = a.music_resume_window_sec != null ? a.music_resume_window_sec : 45;
  $('agCotFallback').value = a.cot_leak_fallback || '';
  $('agPromiseFallback').value = a.ungrounded_promise_fallback || '';
  $('agEnMusic').checked = !!a.enable_music_tool;
  $('agEnWeather').checked = !!a.enable_weather_tool;
  $('agEnReminder').checked = !!a.enable_reminder_tool;
  $('agEnMemory').checked = !!a.enable_memory_tool;
  $('agEnWeb').checked = !!a.enable_web_tool;
  if (Array.isArray(data.reflex_order) && data.reflex_order.length) reflexOrder = data.reflex_order;
  renderReflexInputs(data.reflex_commands || {});
}

function fillAsrTuning(data) {
  const t = data.asr_tuning || {};
  $('asrSilenceMs').value = t.silence_ms != null ? t.silence_ms : '';
  $('asrFastCutMs').value = t.fast_cut_silence_ms != null ? t.fast_cut_silence_ms : '';
  $('asrIncompleteHoldMs').value = t.incomplete_hold_ms != null ? t.incomplete_hold_ms : '';
  $('asrRmsThresh').value = t.rms_threshold != null ? t.rms_threshold : '';
  $('asrHoldRatio').value = t.hold_rms_ratio != null ? t.hold_rms_ratio : '';
  $('asrAdaptiveMult').value = t.adaptive_noise_mult != null ? t.adaptive_noise_mult : 1.45;
  $('asrAdaptiveCap').value = t.adaptive_noise_cap != null ? t.adaptive_noise_cap : 0.045;
  $('asrMinSpeechMs').value = t.min_speech_ms != null ? t.min_speech_ms : '';
  $('asrMaxUttMs').value = t.max_utterance_ms != null ? t.max_utterance_ms : '';
  $('asrPreRollMs').value = t.pre_roll_ms != null ? t.pre_roll_ms : '';
  $('asrWakeWinSec').value = t.wake_window_sec != null ? t.wake_window_sec : '';
  $('asrKwsSuppressMs').value = t.kws_suppress_ms != null ? t.kws_suppress_ms : '';
  $('asrPlaybackDrainMs').value = t.kws_playback_drain_ms != null ? t.kws_playback_drain_ms : 280;
  $('asrBargeIn').value = t.barge_in_enabled ? 'true' : 'false';
  $('asrBargeInRms').value = t.barge_in_rms_threshold != null ? t.barge_in_rms_threshold : '';
  $('asrBargeInMinMs').value = t.barge_in_min_speech_ms != null ? t.barge_in_min_speech_ms : '';
  $('asrFollowUpDropMs').value = t.follow_up_max_utterance_drop_ms != null ? t.follow_up_max_utterance_drop_ms : '';
  $('asrMaxClarify').value = t.max_clarify_extends != null ? t.max_clarify_extends : '';
  $('asrIncompletePhrases').value = (data.incomplete_phrases || []).join(', ');
}

function fillWakeWords(data) {
  $('wkEchoes').value = (data.wake_prompt_echoes || []).join(', ');
  $('wkPrefixes').value = (data.wake_prefix_tokens || []).join(', ');
  $('wkNear').value = (data.near_wake_prefixes || []).join(', ');
  $('wkVerbs').value = (data.prompt_verb_prefixes || []).join(', ');
}

function fillWeatherConfig(data) {
  const w = data.weather || {};
  $('wEnabled').checked = !!w.enabled;
  $('wDefaultCity').value = w.default_city || '北京';
  $('wTimeoutSec').value = w.timeout_sec != null ? w.timeout_sec : 8;
}

async function saveWeatherConfig() {
  $('saveWeatherBtn').disabled = true;
  try {
    const city = $('wDefaultCity').value.trim();
    if (!city) throw new Error('默认城市不能为空');
    const timeout = parseInt($('wTimeoutSec').value, 10);
    if (Number.isNaN(timeout)) throw new Error('查询超时必须是有效整数');
    const data = await api('/admin/api/config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        weather: {
          enabled: $('wEnabled').checked,
          default_city: city,
          timeout_sec: timeout
        }
      })
    });
    if (data.content) $('configText').value = data.content;
    fillWeatherConfig(data);
    fillAgentTuning(data);
    setStatus($('weatherSaveStatus'), data.message || '天气配置已热生效', true);
    await loadStatus();
  } catch (e) {
    setStatus($('weatherSaveStatus'), e.message, false);
  } finally {
    $('saveWeatherBtn').disabled = false;
  }
}

async function loadConfig() {
  try {
    const data = await api('/admin/api/config');
    $('configPath').textContent = data.path || '(in-memory)';
    $('configText').value = data.content || '';
    fillAgentTuning(data);
    fillWeatherConfig(data);
    fillAsrTuning(data);
    fillWakeWords(data);
    setStatus($('configStatus'), data.message || '已读取', true);
  } catch (e) {
    setStatus($('configStatus'), e.message, false);
  }
}

async function saveAgentTuning() {
  $('saveAgentTuningBtn').disabled = true;
  try {
    const num = (id) => {
      const v = parseInt($(id).value, 10);
      if (Number.isNaN(v)) throw new Error('参数 ' + id + ' 必须是有效整数');
      return v;
    };
    const rx = {};
    reflexOrder.forEach((act) => {
      const el = $('rx_' + act);
      rx[act] = el ? parseWordList(el.value) : [];
    });
    const data = await api('/admin/api/config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        agent_tuning: {
          voice_max_tokens: num('agMaxTok'),
          failover_cooldown_sec: num('agFailCool'),
          max_full_tools: num('agMaxFullTools'),
          compact_max_messages: num('agCompactMsgs'),
          compact_max_chars: num('agCompactChars'),
          slow_wait_cue_ms: num('agWaitCueMs'),
          music_resume_window_sec: num('agMusicWinSec'),
          cot_leak_fallback: $('agCotFallback').value.trim(),
          ungrounded_promise_fallback: $('agPromiseFallback').value.trim(),
          enable_music_tool: $('agEnMusic').checked,
          enable_weather_tool: $('agEnWeather').checked,
          enable_reminder_tool: $('agEnReminder').checked,
          enable_memory_tool: $('agEnMemory').checked,
          enable_web_tool: $('agEnWeb').checked
        },
        reflex_commands: rx
      })
    });
    if (data.content) $('configText').value = data.content;
    fillAgentTuning(data);
    fillWeatherConfig(data);
    setStatus($('agentTuningStatus'), data.message || '已热生效', true);
    await loadStatus();
  } catch (e) {
    setStatus($('agentTuningStatus'), e.message, false);
  } finally {
    $('saveAgentTuningBtn').disabled = false;
  }
}

async function saveAsrTuning() {
  $('saveAsrTuningBtn').disabled = true;
  try {
    const num = (id, isFloat) => {
      const v = isFloat ? parseFloat($(id).value) : parseInt($(id).value, 10);
      if (Number.isNaN(v)) throw new Error('参数 ' + id + ' 必须是有效数字');
      return v;
    };
    const data = await api('/admin/api/config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        asr_tuning: {
          silence_ms: num('asrSilenceMs', false),
          fast_cut_silence_ms: num('asrFastCutMs', false),
          incomplete_hold_ms: num('asrIncompleteHoldMs', false),
          rms_threshold: num('asrRmsThresh', true),
          hold_rms_ratio: num('asrHoldRatio', true),
          adaptive_noise_mult: num('asrAdaptiveMult', true),
          adaptive_noise_cap: num('asrAdaptiveCap', true),
          min_speech_ms: num('asrMinSpeechMs', false),
          max_utterance_ms: num('asrMaxUttMs', false),
          pre_roll_ms: num('asrPreRollMs', false),
          wake_window_sec: num('asrWakeWinSec', false),
          kws_suppress_ms: num('asrKwsSuppressMs', false),
          kws_playback_drain_ms: num('asrPlaybackDrainMs', false),
          barge_in_enabled: $('asrBargeIn').value === 'true',
          barge_in_rms_threshold: num('asrBargeInRms', true),
          barge_in_min_speech_ms: num('asrBargeInMinMs', false),
          follow_up_max_utterance_drop_ms: num('asrFollowUpDropMs', false),
          max_clarify_extends: num('asrMaxClarify', false)
        },
        incomplete_phrases: parseWordList($('asrIncompletePhrases').value)
      })
    });
    if (data.content) $('configText').value = data.content;
    fillAsrTuning(data);
    setStatus($('asrTuningStatus'), data.message || '已实时生效', true);
    await loadStatus();
  } catch (e) {
    setStatus($('asrTuningStatus'), e.message, false);
  } finally {
    $('saveAsrTuningBtn').disabled = false;
  }
}

async function saveWakeWords() {
  $('saveWakeWordsBtn').disabled = true;
  try {
    const data = await api('/admin/api/config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        wake_prompt_echoes: parseWordList($('wkEchoes').value),
        wake_prefix_tokens: parseWordList($('wkPrefixes').value),
        near_wake_prefixes: parseWordList($('wkNear').value),
        prompt_verb_prefixes: parseWordList($('wkVerbs').value)
      })
    });
    if (data.content) $('configText').value = data.content;
    fillWakeWords(data);
    setStatus($('wakeWordsStatus'), data.message || '已实时生效', true);
    await loadStatus();
  } catch (e) {
    setStatus($('wakeWordsStatus'), e.message, false);
  } finally {
    $('saveWakeWordsBtn').disabled = false;
  }
}

async function saveConfig() {
  $('saveCfgBtn').disabled = true;
  try {
    const data = await api('/admin/api/config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ content: $('configText').value })
    });
    fillAgentTuning(data);
    fillAsrTuning(data);
    fillWakeWords(data);
    setStatus($('configStatus'), data.message || '已保存', true);
    await loadStatus();
  } catch (e) {
    setStatus($('configStatus'), e.message, false);
  } finally {
    $('saveCfgBtn').disabled = false;
  }
}

async function loadSoul() {
  try {
    const data = await api('/admin/api/soul');
    $('soulPath').textContent = data.path || '';
    $('soulText').value = data.content || '';
    $('soulTailAnchor').textContent = data.tail_anchor || '';
  } catch (e) {
    setStatus($('soulStatus'), '读取 soul.md 失败: ' + e.message, false);
  }
}

async function saveSoul() {
  $('saveSoulBtn').disabled = true;
  try {
    const data = await api('/admin/api/soul', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ content: $('soulText').value })
    });
    setStatus($('soulStatus'), data.message || '已保存', true);
  } catch (e) {
    setStatus($('soulStatus'), e.message, false);
  } finally {
    $('saveSoulBtn').disabled = false;
  }
}

function selectProfile(rec) {
  $('profileSpeaker').value = rec ? rec.speaker_id : '';
  $('profileContent').value = rec ? rec.content : '# 新成员\n\n- 在这里填写称呼、喜好或说话风格';
  setStatus($('profileStatus'), '', true);
}

async function loadProfiles() {
  try {
    const data = await api('/admin/api/profiles');
    profilesCache = data.profiles || [];
    const el = $('profileList');
    el.innerHTML = '';
    $('profileEmpty').textContent = profilesCache.length ? '' : '暂无成员画像（点击「新建成员画像」添加）';
    profilesCache.forEach((p) => {
      const div = document.createElement('div');
      div.className = 'list-item';
      const t = document.createElement('div');
      t.className = 'title';
      t.textContent = p.speaker_id + '.md';
      const d = document.createElement('div');
      d.className = 'desc';
      d.textContent = '更新: ' + fmtTime(p.updated_at);
      div.appendChild(t);
      div.appendChild(d);
      div.onclick = () => selectProfile(p);
      el.appendChild(div);
    });
    if (profilesCache.length && !$('profileSpeaker').value.trim()) selectProfile(profilesCache[0]);
  } catch (e) {
    $('profileEmpty').textContent = '读取失败: ' + e.message;
  }
}

async function saveProfile() {
  const id = $('profileSpeaker').value.trim();
  if (!id) { setStatus($('profileStatus'), '请先填写 speaker_id', false); return; }
  $('saveProfileBtn').disabled = true;
  try {
    const data = await api('/admin/api/profiles/' + encodeURIComponent(id), {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ content: $('profileContent').value })
    });
    setStatus($('profileStatus'), data.message || '已保存', true);
    await loadProfiles();
  } catch (e) {
    setStatus($('profileStatus'), e.message, false);
  } finally {
    $('saveProfileBtn').disabled = false;
  }
}

async function delProfile() {
  const id = $('profileSpeaker').value.trim();
  if (!id || !confirm('确认删除画像 ' + id + '.md ？')) return;
  try {
    const data = await api('/admin/api/profiles/' + encodeURIComponent(id), { method: 'DELETE' });
    setStatus($('profileStatus'), data.message || '已删除', true);
    $('profileSpeaker').value = '';
    $('profileContent').value = '';
    await loadProfiles();
  } catch (e) {
    setStatus($('profileStatus'), e.message, false);
  }
}

function selectExtSkill(rec) {
  if (!rec) {
    $('extName').value = '';
    $('extScriptName').value = 'run.py';
    $('extSpecJson').value = JSON.stringify({
      name: 'my_skill',
      description: '示例外部脚本技能描述',
      enabled: true,
      tags: ['示例'],
      command: ['python3', 'run.py'],
      timeout_ms: 5000,
      parameters: { type: 'object', properties: { query: { type: 'string' } } }
    }, null, 2);
    $('extSkillMd').value = '当用户需要执行此技能时调用。';
    $('extScriptContent').value = '#!/usr/bin/env python3\nimport json, sys\nreq = json.loads(sys.stdin.readline() or "{}")\nprint(json.dumps({"ok": True, "result": "hello " + str(req.get("args", {}))}, ensure_ascii=False))\n';
    setStatus($('extSaveStatus'), '', true);
    setStatus($('extTestResult'), '', true);
    return;
  }
  $('extName').value = rec.name || '';
  $('extScriptName').value = rec.script_name || '';
  $('extSpecJson').value = rec.spec_json || '';
  $('extSkillMd').value = rec.skill_md || '';
  $('extScriptContent').value = rec.script_content || '';
  setStatus($('extSaveStatus'), rec.has_error ? ('JSON 错误: ' + rec.error) : '', !rec.has_error);
  setStatus($('extTestResult'), '', true);
}

async function loadExtSkills() {
  try {
    const data = await api('/admin/api/ext-skills');
    $('extSkillsDir').textContent = data.dir || '';
    extSkillsCache = data.skills || [];
    const el = $('extSkillList');
    el.innerHTML = '';
    $('extSkillEmpty').textContent = extSkillsCache.length ? '' : '暂无外部脚本技能（点击「新建技能」创建）';
    extSkillsCache.forEach((s) => {
      const div = document.createElement('div');
      div.className = 'list-item';
      const t = document.createElement('div');
      t.className = 'title';
      const nm = document.createElement('span');
      nm.textContent = s.name;
      const b = document.createElement('span');
      b.className = 'badge ' + (s.has_error ? 'off' : (s.enabled ? 'ok' : 'warn'));
      b.textContent = s.has_error ? '配置错误' : (s.enabled ? '已启用' : '已禁用');
      t.appendChild(nm);
      t.appendChild(b);
      const d = document.createElement('div');
      d.className = 'desc';
      d.textContent = (s.spec && s.spec.description) || s.error || '(无描述)';
      div.appendChild(t);
      div.appendChild(d);
      div.onclick = () => selectExtSkill(s);
      el.appendChild(div);
    });
    if (extSkillsCache.length && !$('extName').value.trim()) selectExtSkill(extSkillsCache[0]);
  } catch (e) {
    $('extSkillEmpty').textContent = '扫描失败: ' + e.message;
  }
}

async function saveExtSkill() {
  const name = $('extName').value.trim();
  if (!name) { setStatus($('extSaveStatus'), '请填写技能名', false); return; }
  $('saveExtBtn').disabled = true;
  try {
    const data = await api('/admin/api/ext-skills/' + encodeURIComponent(name), {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        spec_json: $('extSpecJson').value,
        skill_md: $('extSkillMd').value,
        script_name: $('extScriptName').value.trim(),
        script_content: $('extScriptContent').value
      })
    });
    setStatus($('extSaveStatus'), data.message || '已保存并热重载', true);
    await loadExtSkills();
    await loadStatus();
  } catch (e) {
    setStatus($('extSaveStatus'), e.message, false);
  } finally {
    $('saveExtBtn').disabled = false;
  }
}

async function testExtSkill() {
  const name = $('extName').value.trim();
  if (!name) { setStatus($('extTestResult'), '请先选择或填写技能名', false); return; }
  let argsObj;
  try {
    argsObj = JSON.parse($('extTestArgs').value || '{}');
  } catch (e) {
    setStatus($('extTestResult'), '测试参数 args 不是合法 JSON: ' + e.message, false);
    return;
  }
  $('testExtBtn').disabled = true;
  try {
    const data = await api('/admin/api/ext-skills/' + encodeURIComponent(name) + '/test', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ args: argsObj })
    });
    if (data.ok) {
      setStatus($('extTestResult'), '成功（' + data.elapsed_ms + ' ms）\n' + (data.output || '(空输出)'), true);
    } else {
      setStatus($('extTestResult'), '失败（' + data.elapsed_ms + ' ms）：' + (data.error || '未知错误'), false);
    }
  } catch (e) {
    setStatus($('extTestResult'), e.message, false);
  } finally {
    $('testExtBtn').disabled = false;
  }
}

async function sendTTS() {
  $('ttsBtn').disabled = true;
  try {
    const data = await api('/admin/api/tts', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ text: $('ttsText').value })
    });
    setStatus($('ttsStatus'), data.message || '已发送', true);
  } catch (e) {
    setStatus($('ttsStatus'), e.message, false);
  } finally {
    $('ttsBtn').disabled = false;
  }
}

async function loadMemories() {
  const sp = $('memFilter').value.trim();
  const tbody = $('memRows');
  tbody.innerHTML = '';
  try {
    const data = await api('/admin/api/memories' + (sp ? '?speaker_id=' + encodeURIComponent(sp) : ''));
    const list = data.memories || [];
    $('memEmpty').textContent = list.length ? '' : '暂无记忆条目';
    list.forEach((f) => {
      const tr = document.createElement('tr');
      tr.appendChild(makeCell(f.id));
      tr.appendChild(makeCell(f.speaker_id));
      tr.appendChild(makeCell(f.fact_key));
      tr.appendChild(makeCell(f.fact_value));
      tr.appendChild(makeCell(f.source));
      tr.appendChild(makeCell(fmtTime(f.updated_at)));
      const tdOp = document.createElement('td');
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'btn danger sm';
      btn.textContent = '删除';
      btn.onclick = async () => {
        if (!confirm('确认删除这条记忆？')) return;
        await api('/admin/api/memories/' + f.id, { method: 'DELETE' });
        await loadMemories();
        await loadStatus();
      };
      tdOp.appendChild(btn);
      tr.appendChild(tdOp);
      tbody.appendChild(tr);
    });
  } catch (e) {
    $('memEmpty').textContent = '读取失败: ' + e.message;
  }
}

async function addMemory() {
  try {
    const data = await api('/admin/api/memories', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        speaker_id: $('memSpeaker').value.trim() || 'default',
        fact_key: $('memKey').value.trim(),
        fact_value: $('memVal').value.trim(),
        source: 'manual'
      })
    });
    setStatus($('memFormStatus'), data.message || '已保存', true);
    $('memKey').value = '';
    $('memVal').value = '';
    await loadMemories();
    await loadStatus();
  } catch (e) {
    setStatus($('memFormStatus'), e.message, false);
  }
}

async function loadSessions() {
  const tbody = $('sessRows');
  tbody.innerHTML = '';
  try {
    const data = await api('/admin/api/sessions');
    const list = data.sessions || [];
    $('sessEmpty').textContent = list.length ? '' : '暂无会话映射';
    list.forEach((s) => {
      const tr = document.createElement('tr');
      tr.appendChild(makeCell(s.session_key));
      tr.appendChild(makeCell(s.speaker_id));
      tr.appendChild(makeCell(s.conversation_id || '-'));
      tr.appendChild(makeCell(fmtTime(s.updated_at)));
      const tdOp = document.createElement('td');
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'btn danger sm';
      btn.textContent = '重置映射';
      btn.onclick = async () => {
        if (!confirm('确认重置 ' + s.session_key + ' 的对话映射？')) return;
        await api('/admin/api/sessions/' + encodeURIComponent(s.session_key), { method: 'DELETE' });
        await loadSessions();
        await loadStatus();
      };
      tdOp.appendChild(btn);
      tr.appendChild(tdOp);
      tbody.appendChild(tr);
    });
  } catch (e) {
    $('sessEmpty').textContent = '读取失败: ' + e.message;
  }
}

async function loadMessages() {
  const sp = $('msgSpeaker').value.trim();
  const tbody = $('msgRows');
  tbody.innerHTML = '';
  try {
    const data = await api('/admin/api/messages?limit=100' + (sp ? '&speaker_id=' + encodeURIComponent(sp) : ''));
    const list = data.messages || [];
    $('msgEmpty').textContent = list.length ? ('共 ' + (data.total || list.length) + ' 条记录') : '暂无会话记录';
    list.forEach((m) => {
      const tr = document.createElement('tr');
      tr.appendChild(makeCell(fmtTime(m.created_at)));
      tr.appendChild(makeCell(m.speaker_id));
      const tdRole = document.createElement('td');
      const badge = document.createElement('span');
      badge.className = 'role ' + (m.role === 'assistant' ? 'assistant' : 'user');
      badge.textContent = m.role;
      tdRole.appendChild(badge);
      tr.appendChild(tdRole);
      tr.appendChild(makeCell(m.content));
      tr.appendChild(makeCell(m.provider || '-'));
      tbody.appendChild(tr);
    });
  } catch (e) {
    $('msgEmpty').textContent = '读取失败: ' + e.message;
  }
}

async function clearMessages() {
  const sp = $('msgSpeaker').value.trim();
  const url = sp ? '/admin/api/messages?speaker_id=' + encodeURIComponent(sp) : '/admin/api/messages?all=true';
  const label = sp ? ('说话人 ' + sp + ' 的') : '全部';
  if (!confirm('确认清空' + label + '会话记录？')) return;
  try {
    await api(url, { method: 'DELETE' });
    await loadMessages();
    await loadStatus();
  } catch (e) {
    alert('清空失败: ' + e.message);
  }
}

document.querySelectorAll('nav.tabs button').forEach((btn) => {
  btn.addEventListener('click', () => {
    document.querySelectorAll('nav.tabs button').forEach((b) => b.classList.remove('active'));
    document.querySelectorAll('section.panel').forEach((p) => p.classList.remove('active'));
    btn.classList.add('active');
    $('tab-' + btn.dataset.tab).classList.add('active');
    if (btn.dataset.tab === 'persona') { loadSoul(); loadProfiles(); }
    if (btn.dataset.tab === 'plugins') loadExtSkills();
    if (btn.dataset.tab === 'memory') loadMemories();
    if (btn.dataset.tab === 'sessions') { loadSessions(); loadMessages(); }
  });
});

$('refreshAllBtn').onclick = () => loadStatus();
$('saveAgentTuningBtn').onclick = () => saveAgentTuning();
$('saveWeatherBtn').onclick = () => saveWeatherConfig();
$('saveAsrTuningBtn').onclick = () => saveAsrTuning();
$('saveWakeWordsBtn').onclick = () => saveWakeWords();
$('saveCfgBtn').onclick = () => saveConfig();
$('reloadCfgBtn').onclick = () => loadConfig();
$('saveSoulBtn').onclick = () => saveSoul();
$('reloadSoulBtn').onclick = () => loadSoul();
$('newProfileBtn').onclick = () => selectProfile(null);
$('reloadProfilesBtn').onclick = () => loadProfiles();
$('saveProfileBtn').onclick = () => saveProfile();
$('delProfileBtn').onclick = () => delProfile();
$('newExtBtn').onclick = () => selectExtSkill(null);
$('reloadExtBtn').onclick = () => loadExtSkills();
$('saveExtBtn').onclick = () => saveExtSkill();
$('testExtBtn').onclick = () => testExtSkill();
$('ttsBtn').onclick = () => sendTTS();
$('addMemBtn').onclick = () => addMemory();
$('loadMemBtn').onclick = () => loadMemories();
$('loadMsgBtn').onclick = () => loadMessages();
$('clearMsgBtn').onclick = () => clearMessages();

loadStatus();
loadConfig();
</script>
</body>
</html>`
