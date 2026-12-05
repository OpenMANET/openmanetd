import { createClient } from '@connectrpc/connect';
import { VideoService } from '../gen/openmanet/video/v1/video_service_pb.js';
import { transport } from './connectClient.js';

export const videoClient = createClient(VideoService, transport);
