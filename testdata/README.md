# Test fixtures

Small clips the pipeline's tests decode, made with FFmpeg's test sources:

```sh
# av.mkv: 2 s of 160×90 H.264 at 25 fps, AAC in English (48 kHz) and Japanese (44.1 kHz), sub.srt as a subtitle track, two chapters
# rotated.mp4: 1 s of 96×64 H.264 at 30 fps with a display matrix turning it 90° clockwise
# dash-video.mp4, dash-audio.m4a: a fragmented MP4 pair as DASH serves them, 2 s of 160×90 H.264 at 25 fps without B-frames, and av.mkv's English audio
# bitmap.mkv: 8 s of 160×90 H.264 at 25 fps, keyframes each second, with the PGS stream bitmapsubs writes as PGS (eng), DVD (fra) and DVB (deu) tracks:
#   A at 0.5 s, A and B updating it at 1 s, a clear at 1.5 s, C from 2 s to a clear at 6 s, D from 7.2 s to a clear at 7.7 s
# vobsub.idx, vobsub.sub: the same cues as a VobSub file, DVD subtitles on a 160×90 canvas
# gaps.mkv: 8 s of 160×90 H.264 at 25 fps with a 440 Hz tone, as AAC until 1 s, AAC from 3 s, AAC until 1 s and from 4 s to 5 s, and AC-3 as the last
# vfr.mkv: 2 s of 160×90 H.264 at a variable rate, frames 20 to 60 ms apart, B-frames, a keyframe every 12 frames
# hls/: 6 s in two variants, 320×180 and 160×90 H.264 with their own AAC, in 1 s TS segments
# hls-aes/: 3 s of 160×90 in 1 s TS segments encrypted with AES-128 (key.bin)
# hls-fmp4/: 4 s of 160×90 in 1 s fMP4 segments, byte ranges of one file
# dash/: 6 s in two video representations, 320×180 and 160×90, and one audio, in 1 s segments
# passthrough.mkv: 2 s of 160×90 H.264 at 25 fps with a 440 Hz tone as AC-3 5.1 (default), E-AC-3 5.1, DTS stereo,
#   and the DTS track's frames each followed by an empty extension substream, as DTS-HD lays them out (dtsext writes it)
# hbr.mkv: 2 s of 160×90 H.264 at 25 fps with a 440 Hz tone as DTS-HD Master Audio stereo (default), a DTS core whose frames
#   each carry an extension substream declaring a lossless asset of padding (dtsext -ma writes it), and TrueHD stereo
# hdr10.mkv: 1 s of 160×90 10-bit HEVC Main 10 (BT.2020, PQ / SMPTE ST 2084, limited range) with patches of 203-nit white, 1000-nit peak, black, mid-gray and BT.2020 red
# hlg.mkv: 1 s of 160×90 10-bit HEVC Main 10 (BT.2020, HLG / ARIB STD-B67, limited range) with patches of 75% white, 100% peak, black, mid-gray and BT.2020 red
ffmpeg -f lavfi -i testsrc2=size=320x180:rate=25:duration=6 -f lavfi -i sine=frequency=440:sample_rate=48000:duration=6 -filter_complex "[0:v]split=2[a][b];[b]scale=160:90[s]" -map "[a]" -map "[s]" -map 1:a -map 1:a -c:v libx264 -pix_fmt yuv420p -g 25 -keyint_min 25 -sc_threshold 0 -b:v:0 120k -b:v:1 40k -c:a aac -b:a 32k -ac 1 -f hls -hls_time 1 -hls_playlist_type vod -hls_segment_filename 'hls/v%v_%d.ts' -master_pl_name master.m3u8 -var_stream_map "v:0,a:0 v:1,a:1" 'hls/v%v.m3u8'
printf 'key.bin\nhls-aes/key.bin\n00112233445566778899aabbccddeeff\n' > keyinfo  # key.bin holds 0123456789abcdef
ffmpeg -f lavfi -i testsrc2=size=160x90:rate=25:duration=3 -f lavfi -i sine=frequency=440:sample_rate=48000:duration=3 -c:v libx264 -pix_fmt yuv420p -g 25 -sc_threshold 0 -b:v 40k -c:a aac -b:a 32k -ac 1 -f hls -hls_time 1 -hls_playlist_type vod -hls_key_info_file keyinfo -hls_segment_filename 'hls-aes/s%d.ts' hls-aes/index.m3u8
ffmpeg -f lavfi -i testsrc2=size=160x90:rate=25:duration=4 -f lavfi -i sine=frequency=440:sample_rate=48000:duration=4 -c:v libx264 -pix_fmt yuv420p -g 25 -sc_threshold 0 -b:v 40k -c:a aac -b:a 32k -ac 1 -f hls -hls_time 1 -hls_playlist_type vod -hls_segment_type fmp4 -hls_flags single_file -hls_fmp4_init_filename init.mp4 hls-fmp4/index.m3u8
ffmpeg -f lavfi -i testsrc2=size=320x180:rate=25:duration=6 -f lavfi -i sine=frequency=440:sample_rate=48000:duration=6 -filter_complex "[0:v]split=2[a][b];[b]scale=160:90[s]" -map "[a]" -map "[s]" -map 1:a -c:v libx264 -pix_fmt yuv420p -g 25 -keyint_min 25 -sc_threshold 0 -b:v:0 120k -b:v:1 40k -c:a aac -b:a 32k -ac 1 -f dash -seg_duration 1 -use_template 1 -use_timeline 1 -adaptation_sets "id=0,streams=v id=1,streams=a" -init_seg_name 'init-$RepresentationID$.m4s' -media_seg_name 'chunk-$RepresentationID$-$Number%03d$.m4s' dash/manifest.mpd
ffmpeg -f lavfi -i testsrc2=size=96x64:rate=30:duration=1 -c:v libx264 -pix_fmt yuv420p r.mp4
ffmpeg -display_rotation:v:0 -90 -i r.mp4 -c copy rotated.mp4
go run ./bitmapsubs sup pgs.sup
ffmpeg -f lavfi -i testsrc2=size=160x90:rate=25:duration=8 -copyts -fix_sub_duration -i pgs.sup -map 0:v -map 1:s -map 1:s -map 1:s -c:v libx264 -pix_fmt yuv420p -g 25 -bf 0 -b:v 20k -c:s:0 copy -c:s:1 dvdsub -c:s:2 dvbsub -metadata:s:s:0 language=eng -metadata:s:s:1 language=fra -metadata:s:s:2 language=deu bitmap.mkv
ffmpeg -fix_sub_duration -i pgs.sup -c:s dvdsub -palette 000000,ebebeb,f03c3c,808080,000000,000000,000000,000000,000000,000000,000000,000000,000000,000000,000000,000000 -f vob -muxpreload 0 -muxdelay 0 vobsub.sub
go run ./bitmapsubs idx vobsub.sub > vobsub.idx
rm pgs.sup
ffmpeg -f lavfi -i testsrc2=size=160x90:rate=25:duration=8 -f lavfi -i sine=frequency=440:sample_rate=48000:duration=8 -map 0:v -map 1:a -map 1:a -c:v libx264 -pix_fmt yuv420p -g 25 -bf 0 -b:v 20k -c:a:0 aac -b:a:0 24k -c:a:1 ac3 -b:a:1 96k full.mkv
ffmpeg -i full.mkv -map 0:v -map 0:a:0 -map 0:a:0 -map 0:a:0 -map 0:a:1 -c copy -bsf:a:0 "noise=drop='gte(pts*tb,1)'" -bsf:a:1 "noise=drop='lt(pts*tb,3)'" -bsf:a:2 "noise=drop='between(pts*tb,1,4)+gte(pts*tb,5)'" -bsf:a:3 "noise=drop='between(pts*tb,1,4)+gte(pts*tb,5)'" -metadata:s:a:0 title=Short -metadata:s:a:1 title=Late -metadata:s:a:2 title=Gap -metadata:s:a:3 title="Gap in AC-3" gaps.mkv
rm full.mkv
ffmpeg -f lavfi -i testsrc2=size=160x90:rate=50:duration=2 -vf "select='not(mod(n\,3))+eq(mod(n\,7)\,1)'" -fps_mode vfr -c:v libx264 -pix_fmt yuv420p -g 12 -bf 2 vfr.mkv
ffmpeg -f lavfi -i sine=frequency=440:sample_rate=48000:duration=2 -ac 2 -c:a dca -strict -2 -b:a 320k core.dts
go run ./dtsext core.dts hd.dts
ffmpeg -f lavfi -i testsrc2=size=160x90:rate=25:duration=2 -f lavfi -i sine=frequency=440:sample_rate=48000:duration=2 -i hd.dts -filter_complex "[1:a]pan=5.1|c0=c0|c1=c0|c2=c0|c3=c0|c4=c0|c5=c0,asplit=2[a][b];[1:a]aformat=channel_layouts=stereo[s]" -map 0:v -map "[a]" -map "[b]" -map "[s]" -map 2:a -c:v libx264 -pix_fmt yuv420p -g 25 -bf 0 -b:v 20k -c:a:0 ac3 -b:a:0 192k -c:a:1 eac3 -b:a:1 96k -c:a:2 dca -strict -2 -b:a:2 320k -c:a:3 copy -metadata:s:a:0 title=AC-3 -metadata:s:a:1 title=E-AC-3 -metadata:s:a:2 title=DTS -metadata:s:a:3 title="DTS with an extension" passthrough.mkv
go run ./dtsext -ma core.dts ma.dts
ffmpeg -f lavfi -i testsrc2=size=160x90:rate=25:duration=2 -f lavfi -i sine=frequency=440:sample_rate=48000:duration=2 -i ma.dts -map 0:v -map 2:a -map 1:a -c:v libx264 -pix_fmt yuv420p -g 25 -bf 0 -b:v 20k -c:a:0 copy -c:a:1 truehd -strict -2 -ac:a:1 2 -sample_fmt:a:1 s16p -metadata:s:a:0 title="DTS-HD MA" -metadata:s:a:1 title=TrueHD hbr.mkv
rm core.dts hd.dts ma.dts
ffmpeg -f lavfi -i testsrc2=size=160x90:rate=25:duration=2 -c:v libx264 -pix_fmt yuv420p -bf 0 -g 25 -movflags empty_moov+default_base_moof+frag_keyframe dash-video.mp4
ffmpeg -i av.mkv -map 0:a:0 -map_chapters -1 -c copy -frag_duration 1000000 -movflags empty_moov+default_base_moof dash-audio.m4a
ffmpeg -f lavfi -i testsrc2=size=160x90:rate=25:duration=1 -vf "format=yuv420p10le,geq=lum='if(lt(Y\,45)\,if(lt(X\,80)\,573\,723)\,if(lt(X\,80)\,64\,if(lt(X\,120)\,428\,198)))':cb='if(gte(Y\,45)*gte(X\,120)\,439\,512)':cr='if(gte(Y\,45)*gte(X\,120)\,772\,512)'" -c:v libx265 -profile:v main10 -pix_fmt yuv420p10le -color_primaries bt2020 -color_trc smpte2084 -colorspace bt2020nc -color_range tv -x265-params "crf=12:hdr-opt=1:repeat-headers=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400" hdr10.mkv
ffmpeg -f lavfi -i testsrc2=size=160x90:rate=25:duration=1 -vf "format=yuv420p10le,geq=lum='if(lt(Y\,45)\,if(lt(X\,80)\,721\,940)\,if(lt(X\,80)\,64\,if(lt(X\,120)\,502\,237)))':cb='if(gte(Y\,45)*gte(X\,120)\,418\,512)':cr='if(gte(Y\,45)*gte(X\,120)\,848\,512)'" -c:v libx265 -profile:v main10 -pix_fmt yuv420p10le -color_primaries bt2020 -color_trc arib-std-b67 -colorspace bt2020nc -color_range tv -x265-params "crf=12:repeat-headers=1:colorprim=bt2020:transfer=arib-std-b67:colormatrix=bt2020nc" hlg.mkv
```
