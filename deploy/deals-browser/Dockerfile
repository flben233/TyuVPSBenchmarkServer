FROM mcr.microsoft.com/playwright/python:v1.55.0-noble
RUN pip install --no-cache-dir playwright==1.55.0 fastapi==0.116.1 uvicorn==0.35.0
WORKDIR /app
COPY browser.py .
USER pwuser
CMD ["uvicorn", "browser:app", "--host", "0.0.0.0", "--port", "8080"]
