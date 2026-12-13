'use strict';
'require view';
'require form';
'require uci';
'require fs';
'require ui';

return view.extend({
	load: function() {
		return uci.load('tingshu');
	},

	render: function() {
		var m, s, o;
		var self = this;

		m = new form.Map('tingshu', _('听书'),
			_('把路由器上的有声书目录做成一个网页书架。手机、平板、电脑在局域网里打开就能听，' +
			  '支持断点记忆、倍速、定时关闭和合集；听书进度保存在各自的浏览器里。'));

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
