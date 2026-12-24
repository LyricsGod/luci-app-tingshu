include $(TOPDIR)/rules.mk

PKG_NAME:=luci-app-tingshu
PKG_VERSION:=1.7.9
PKG_RELEASE:=1
PKG_LICENSE:=MIT
PKG_MAINTAINER:=tingshu

PKG_BUILD_DIR:=$(BUILD_DIR)/$(PKG_NAME)

include $(INCLUDE_DIR)/package.mk

define Package/luci-app-tingshu
  SECTION:=luci
  CATEGORY:=LuCI
  SUBMENU:=3. Applications
  TITLE:=听书 - 局域网有声书书架
  DEPENDS:=+uhttpd +luci-base
  PKGARCH:=all
endef

define Package/luci-app-tingshu/description
 把路由器上的有声书目录做成网页书架：断点记忆、倍速、定时关闭、合集。
 手机/电脑在局域网里用浏览器打开即可，无需安装客户端。
endef

define Package/luci-app-tingshu/conffiles
/etc/config/tingshu
endef

define Package/luci-app-tingshu/postinst
#!/bin/sh
[ -n "$${IPKG_INSTROOT}" ] || {
	/etc/init.d/tingshu enable
	/etc/init.d/tingshu restart
}
exit 0
endef

define Package/luci-app-tingshu/prerm
#!/bin/sh
[ -n "$${IPKG_INSTROOT}" ] || {
	/etc/init.d/tingshu stop
	/etc/init.d/tingshu disable
}
exit 0
endef

define Build/Prepare
	mkdir -p $(PKG_BUILD_DIR)
endef

define Build/Configure
endef

define Build/Compile
endef

# 可选：把预编译好的 tingshu-server 放进包里（SDK 里通常没有 Go 工具链）。
# 产物由 `server/scripts/build.sh <架构>` 生成，放到 openwrt/src/bin/tingshu-server。
# 没放就只打旧 CGI 版，init.d 会自动退回 legacy 模式。

define Package/luci-app-tingshu/install
	$(INSTALL_DIR) $(1)/usr/share/tingshu/www
	$(INSTALL_DATA) ./src/www/index.html $(1)/usr/share/tingshu/www/
	$(INSTALL_DATA) ./src/www/styles.css $(1)/usr/share/tingshu/www/
	$(INSTALL_DATA) ./src/www/app.js $(1)/usr/share/tingshu/www/
	$(INSTALL_DATA) ./src/www/icon.svg $(1)/usr/share/tingshu/www/
	$(INSTALL_DATA) ./src/www/manifest.webmanifest $(1)/usr/share/tingshu/www/

	$(INSTALL_DIR) $(1)/usr/lib/tingshu/api
	$(INSTALL_BIN) ./files/usr/lib/tingshu/scan.sh $(1)/usr/lib/tingshu/scan.sh
	$(INSTALL_BIN) ./files/usr/lib/tingshu/scanjob.sh $(1)/usr/lib/tingshu/scanjob.sh
	$(INSTALL_BIN) ./files/usr/lib/tingshu/scanjob-legacy.sh $(1)/usr/lib/tingshu/scanjob-legacy.sh
	$(INSTALL_DATA) ./files/usr/lib/tingshu/auth.sh $(1)/usr/lib/tingshu/auth.sh
	$(INSTALL_DATA) ./files/usr/lib/tingshu/http.sh $(1)/usr/lib/tingshu/http.sh
	$(INSTALL_DATA) ./files/usr/lib/tingshu/durations.pl $(1)/usr/lib/tingshu/durations.pl
	# 接口脚本整目录安装（新增接口不用再改这里）
	$(INSTALL_BIN) ./files/usr/lib/tingshu/api/* $(1)/usr/lib/tingshu/api/

	# 新服务二进制（可选）：没有 src/bin/tingshu-server 时只打旧 CGI 版
	$(INSTALL_DIR) $(1)/usr/bin
	if [ -f ./src/bin/tingshu-server ]; then \
		$(INSTALL_BIN) ./src/bin/tingshu-server $(1)/usr/bin/tingshu-server; \
	fi

	$(INSTALL_DIR) $(1)/etc/init.d
	$(INSTALL_BIN) ./files/etc/init.d/tingshu $(1)/etc/init.d/tingshu

	$(INSTALL_DIR) $(1)/etc/config
	$(INSTALL_CONF) ./files/etc/config/tingshu $(1)/etc/config/tingshu

	$(INSTALL_DIR) $(1)/etc/uci-defaults
	$(INSTALL_BIN) ./files/etc/uci-defaults/90-luci-app-tingshu $(1)/etc/uci-defaults/90-luci-app-tingshu

	$(INSTALL_DIR) $(1)/usr/share/luci/menu.d
	$(INSTALL_DATA) ./root/usr/share/luci/menu.d/luci-app-tingshu.json $(1)/usr/share/luci/menu.d/

	$(INSTALL_DIR) $(1)/usr/share/rpcd/acl.d
	$(INSTALL_DATA) ./root/usr/share/rpcd/acl.d/luci-app-tingshu.json $(1)/usr/share/rpcd/acl.d/

	$(INSTALL_DIR) $(1)/www/luci-static/resources/view/tingshu
	$(INSTALL_DATA) ./htdocs/luci-static/resources/view/tingshu/main.js $(1)/www/luci-static/resources/view/tingshu/main.js
endef

$(eval $(call BuildPackage,luci-app-tingshu))
