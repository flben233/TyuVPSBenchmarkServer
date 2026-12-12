FROM mcr.microsoft.com/playwright/python:v1.55.0-noble
RUN pip install --no-cache-dir playwright==1.55.0 fastapi==0.116.1 uvicorn==0.35.0
WORKDIR /app
COPY browser.py .
ENV PYTHONUNBUFFERED=1
EXPOSE 8080
USER pwuser
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD python -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8080/healthz', timeout=2)"
CMD ["uvicorn", "browser:app", "--host", "0.0.0.0", "--port", "8080"]
