'use strict';
'require view';
'require form';
'require uci';
'require fs';
'require ui';

return view.extend({
	load: function() {
		var self = this;

		return uci.load('tingshu').then(function() {
			return fs.stat('/usr/bin/tingshu-server').catch(function() { return null; });
		}).then(function(st) {
			self.serverBin = st;
			self.serverAlive = false;

			/* 只有装了二进制才去探控制 socket：旧实现没有这个文件，探了也只会失败 */
			if (!st)
				return;

			/* 走 scanjob.sh ping：这个路径已经在 rpcd ACL 里；
			   直接 exec /usr/bin/tingshu-server 会被 ACL 拒绝，状态永远显示未响应。 */
			return fs.exec('/usr/lib/tingshu/scanjob.sh', [ 'ping' ]).then(function(res) {
				self.serverAlive = !!(res && res.code === 0);
			}).catch(function() {
				self.serverAlive = false;
			});
		});
	},

	render: function() {
		var m, s, o;
		var self = this;

		m = new form.Map('tingshu', _('听书'),
			_('把路由器上的有声书目录做成一个网页书架。手机、平板、电脑在局域网里打开就能听，' +
			  '支持断点记忆、倍速、定时关闭和合集。服务端支持新服务（tingshu-server）和旧 CGI 两种实现，' +
			  '接口与数据目录完全一致，可随时切换。'));

		s = m.section(form.NamedSection, 'main', 'tingshu');
		s.anonymous = true;
		s.addremove = false;

		o = s.option(form.Flag, 'enabled', _('启用服务'),
			_('关闭后停止监听端口，网页将无法访问。'));
		o.default = '1';
		o.rmempty = false;

		o = s.option(form.Value, 'port', _('网页端口'),
			_('浏览器用 http://路由器IP:端口/ 访问。默认 8686，修改后需要保存并应用。'));
		o.datatype = 'port';
		o.placeholder = '8686';
		o.default = '8686';
		o.rmempty = false;

		o = s.option(form.Value, 'books_dir', _('书架目录'),
			_('路由器上存放有声书的路径。每个子文件夹算一本书，文件夹名就是书名。' +
			  '常见位置：U 盘 /mnt/sda1、移动硬盘 /mnt/sdb1，或用 mount 挂进来的网络共享。'));
		o.placeholder = '/mnt/audiobooks';
		o.default = '/mnt/audiobooks';
		o.rmempty = false;

		o = s.option(form.ListValue, 'server', _('服务端实现'),
			_('自动：装了 tingshu-server 就用新服务，否则用旧的 uhttpd + shell CGI。' +
			  '两种实现的接口和 /etc/tingshu 数据格式完全一致，可以随时切换。'));
		o.value('auto', _('自动（推荐）'));
		o.value('go', _('新服务（tingshu-server）'));
		o.value('legacy', _('旧实现（uhttpd + shell CGI）'));
		o.default = 'auto';
		o.rmempty = false;

		o = s.option(form.DummyValue, '_serverinfo', _('当前状态'));
		o.rawhtml = true;
		o.cfgvalue = function() {
			var configured = uci.get('tingshu', 'main', 'server') || 'auto';
			var hasBin = !!self.serverBin;
			var mode;

			if (configured === 'go')
				mode = _('新服务（tingshu-server）');
			else if (configured === 'legacy')
				mode = _('旧实现（uhttpd + shell CGI）');
			else
				mode = hasBin ? _('自动：新服务（tingshu-server）') : _('自动：旧实现（uhttpd + shell CGI）');

			var lines = [
				E('div', {}, _('配置：%s').format(mode)),
				E('div', { 'class': 'cbi-value-description' },
					hasBin
						? (self.serverAlive ? _('检测到 tingshu-server 二进制，控制 socket 正常（新服务正在运行）。')
						                    : _('检测到 tingshu-server 二进制，但控制 socket 未响应（服务未启动，或当前用的是旧实现）。'))
						: _('未找到 /usr/bin/tingshu-server，将使用旧实现。'))
			];

			if (configured === 'go' && !hasBin)
				lines.push(E('div', { 'style': 'color:#c00' },
					_('配置要求用新服务，但二进制不存在，启动时会自动退回旧实现。')));

			return E('div', {}, lines);
		};

		o = s.option(form.Value, 'flush_interval', _('写盘间隔'),
			_('进度、合集、暂停记录在内存里合并后多久落盘一次，支持 5s / 1m 这类写法，默认 30s。' +
			  '调大能减少闪存写入，代价是断电时最多丢一个周期的数据。'));
		o.placeholder = '30s';
		o.default = '30s';
		o.rmempty = false;

		o = s.option(form.Value, 'duration_workers', _('时长计算并发'),
			_('同时解析多少个音频文件的时长，默认 3。路由器性能弱或网盘慢时调小，避免把 NAS 压垮。'));
		o.datatype = 'range(1,16)';
		o.placeholder = '3';
		o.default = '3';
		o.rmempty = false;

		o = s.option(form.Value, 'scan_workers', _('扫描并发'),
			_('扫描时同时读取多少个顶层目录，默认 4。网盘延迟高时适当调大，本地盘保持默认即可。'));
		o.datatype = 'range(1,16)';
		o.placeholder = '4';
		o.default = '4';
		o.rmempty = false;

		o = s.option(form.Flag, 'scan_stat_files', _('扫描时统计文件信息'),
			_('扫描时顺带记录每个文件的大小和修改时间，用于媒体体积统计和时长缓存校验。' +
			  '关掉能减少网盘上的 stat 往返，但备份页的媒体体积和时长缓存会退化。'));
		o.default = '1';
		o.rmempty = false;

		o = s.option(form.DummyValue, '_url', _('访问地址'));
		o.rawhtml = true;
		o.cfgvalue = function() {
			var port = uci.get('tingshu', 'main', 'port') || '8686';
			var url = 'http://' + window.location.hostname + ':' + port + '/';
			return E('a', { 'href': url, 'target': '_blank', 'rel': 'noreferrer' }, [ url ]);
		};

		/* 扫描改成后台任务：点一下立刻返回，进度靠轮询。
		   以前是同步 exec，网盘上要几十秒，直接撞穿 LuCI 的 20 秒 XHR 上限，
		   界面只会弹 "XHR request timed out"。 */
		o = s.option(form.DummyValue, '_scanjob', _('书库扫描'));
		o.rawhtml = true;
		o.cfgvalue = function() {
			/* 必须返回 DOM 节点：rawhtml 只是跳过转义，字符串仍按纯文本插入。
			   状态文字由 startScanPoll() 轮询后写进 #tingshu-scanstate。 */
			return E('div', {}, [
				E('div', { 'id': 'tingshu-scanstate' }, _('正在读取扫描状态…')),
				E('div', { 'class': 'cbi-value-description' },
					_('扫描在后台进行，可以离开本页；书多或书架在网盘上时需要几十秒到几分钟。'))
			]);
		};

		o = s.option(form.Button, '_scan', _('书库维护'));
		o.inputtitle = _('重新扫描书库');
		o.inputstyle = 'apply';
		o.onclick = function() {
			return self.handleScan();
		};

		o = s.option(form.Button, '_restart', ' ');
		o.inputtitle = _('重启服务');
		o.inputstyle = 'reload';
		o.onclick = function() {
			return fs.exec('/etc/init.d/tingshu', [ 'restart' ]).then(function() {
				ui.addNotification(null, E('p', {}, _('服务已重启。')), 'info');
			}).catch(function(e) {
				ui.addNotification(null, E('p', {}, _('重启失败：%s').format(e.message)), 'error');
			});
		};

		var view = m.render();

		/* 打开页面先探一次：如果上次的扫描还在后台跑，直接接上进度显示 */
		window.setTimeout(function() {
			self.runScanJob('status').then(function(st) {
				self.paintScanState(st);
				if (st && (st.state === 'running' || st.state === 'starting'))
					self.startScanPoll();
			});
		}, 100);

		return view;
	},

	/* ---------- 后台扫描：状态轮询 ---------- */

	scanPoll: null,
	scanTimer: null,

	runScanJob: function(action) {
		/* 通过 ubus file exec 调用 scanjob.sh：
		   start / status 都在毫秒级返回，绝不会触发 XHR 超时。 */
		return fs.exec('/usr/lib/tingshu/scanjob.sh', [ action ]).then(function(res) {
			var out = (res.stdout || '').trim();
			var line = out.split('\n').pop() || '{}';
			try {
				return JSON.parse(line);
			} catch (e) {
				return { ok: false, error: _('扫描状态返回格式异常') };
			}
		});
	},

	paintScanState: function(st) {
		var box = document.getElementById('tingshu-scanstate');
		if (!box || !st)
			return;

		var text;
		switch (st.state) {
		case 'running':
		case 'starting':
			text = _('正在扫描：%s（已用 %d 秒）').format(st.phase || _('准备中'), st.elapsed || 0);
			box.style.color = '#0a7';
			break;
		case 'done':
			text = _('扫描完成：%d 本书，%d 个音频（用时 %d 秒）')
				.format(st.books || 0, st.tracks || 0, st.elapsed || 0);
			box.style.color = '#0a0';
			break;
		case 'failed':
			text = _('扫描失败：%s').format(st.error || _('未知原因'));
			box.style.color = '#c00';
			break;
		default:
			text = _('还没有扫描记录。点下面的「重新扫描书库」开始。');
			box.style.color = '';
		}
		box.textContent = text;
	},

	stopScanPoll: function() {
		if (this.scanTimer) {
			window.clearInterval(this.scanTimer);
			this.scanTimer = null;
		}
	},

	startScanPoll: function() {
		var self = this;

		if (self.scanTimer)
			return;

		self.scanTimer = window.setInterval(function() {
			self.runScanJob('status').then(function(st) {
				self.paintScanState(st);

				if (st && (st.state === 'running' || st.state === 'starting'))
					return;

				self.stopScanPoll();

				if (st && st.state === 'done') {
					ui.addNotification(null, E('p', {},
						_('扫描完成：%d 本书，%d 个音频。').format(st.books || 0, st.tracks || 0)),
						'info');
				}
				else if (st && st.state === 'failed') {
					ui.addNotification(null, E('p', {},
						_('扫描失败：%s').format(st.error || _('未知原因'))), 'error');
				}
			});
		}, 2000);
	},

	handleSaveApply: function(ev, mode) {
		/* 保存后显式重启服务：不依赖 reload_config 的 config.change 通知，
		   某些固件上它不会为第三方包投递事件 */
		return this.super('handleSaveApply', [ ev, mode ]).then(function() {
			return fs.exec('/etc/init.d/tingshu', [ 'restart' ]);
		}).then(function(res) {
			if (res.code !== 0)
				ui.addNotification(null,
					E('p', {}, _('设置已保存，但服务重启返回 %d，请点「重启服务」再试。').format(res.code)),
					'warning');
		}).catch(function(e) {
			ui.addNotification(null,
				E('p', {}, _('设置已保存，但重启服务失败：%s').format(e.message)), 'warning');
		});
	},

	handleScan: function() {
		var self = this;

		return this.runScanJob('start').then(function(st) {
			self.paintScanState(st);

			if (st && st.ok === false) {
				ui.addNotification(null,
					E('p', {}, _('扫描启动失败：%s').format(st.error || _('未知原因'))), 'error');
				return;
			}

			ui.addNotification(null,
				E('p', {}, _('扫描已在后台开始，进度会自动刷新。')), 'info');

			self.startScanPoll();
		}).catch(function(e) {
			ui.addNotification(null,
				E('p', {}, _('扫描启动失败：%s').format(e.message)), 'error');
		});
	}
});
