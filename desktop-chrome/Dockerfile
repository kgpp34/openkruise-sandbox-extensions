FROM python:3.11-slim-bookworm

ARG INSTALL_PLAYWRIGHT=1
ARG PIP_INDEX_URL=https://pypi.org/simple

ENV DEBIAN_FRONTEND=noninteractive \
    DISPLAY=:99 \
    SCREEN_WIDTH=1280 \
    SCREEN_HEIGHT=720 \
    SCREEN_DEPTH=24 \
    NOVNC_PORT=6080 \
    CDP_PORT=9222 \
    DESKTOP_API_PORT=8080 \
    START_URL=about:blank \
    LANG=zh_CN.UTF-8 \
    LC_ALL=zh_CN.UTF-8

# 安装虚拟桌面 (Xvfb + openbox)、Web VNC (x11vnc + noVNC)、Chromium、中文字体与 Computer Use 工具
RUN apt-get update && apt-get install -y --no-install-recommends \
      xvfb \
      openbox \
      x11vnc \
      novnc \
      websockify \
      chromium \
      fonts-wqy-zenhei \
      fonts-noto-color-emoji \
      fontconfig \
      locales \
      xdotool \
      scrot \
      xclip \
      wmctrl \
      dbus-x11 \
      procps \
      curl \
      ca-certificates \
    && sed -i 's/^# *zh_CN.UTF-8 UTF-8/zh_CN.UTF-8 UTF-8/' /etc/locale.gen \
    && locale-gen \
    && fc-cache -fv \
    && rm -rf /var/lib/apt/lists/*

# 可选安装 Playwright（复用系统已装的 /usr/bin/chromium，不重复下载浏览器）
RUN if [ "${INSTALL_PLAYWRIGHT}" = "1" ]; then \
      pip install --no-cache-dir -i "${PIP_INDEX_URL}" playwright; \
    fi

# 统一非 root 用户（uid=1000，与既有沙箱安全基线一致）
RUN groupadd -g 1000 user \
    && useradd -m -u 1000 -g 1000 -s /bin/bash user \
    && mkdir -p /workspace /opt/desktop /home/user/.config/openbox \
    && chown -R 1000:1000 /workspace /opt/desktop /home/user

COPY --chown=1000:1000 desktop_api.py /opt/desktop/desktop_api.py
COPY --chown=1000:1000 entrypoint.sh /opt/desktop/entrypoint.sh
RUN chmod +x /opt/desktop/entrypoint.sh /opt/desktop/desktop_api.py

USER 1000:1000
WORKDIR /workspace

EXPOSE 6080 8080 9222

ENTRYPOINT ["/opt/desktop/entrypoint.sh"]
